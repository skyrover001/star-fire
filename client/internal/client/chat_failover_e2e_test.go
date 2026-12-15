//go:build failover_e2e

package client

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"star-fire/client/internal/config"
	gwconfig "star-fire/config"
	"star-fire/internal/models"
	"star-fire/internal/service"
	"star-fire/pkg/public"
	"star-fire/routes"
)

const testUsage = `{"prompt_tokens":1000,"completion_tokens":200,"total_tokens":1200,"prompt_tokens_details":{"cached_tokens":400}}`

type chatScript func(http.ResponseWriter, *http.Request, bool)

func chatHTTPError(status int, body, retryAfter string) chatScript {
	return func(w http.ResponseWriter, _ *http.Request, _ bool) {
		w.Header().Set("Content-Type", "application/json")
		if retryAfter != "" {
			w.Header().Set("Retry-After", retryAfter)
		}
		w.WriteHeader(status)
		fmt.Fprint(w, body)
	}
}

func chatSuccess(w http.ResponseWriter, _ *http.Request, stream bool) {
	if !stream {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"id":"won","model":"M","choices":[{"index":0,"message":{"role":"assistant","content":"only-from-B"},"finish_reason":"stop"}],"usage":%s}`, testUsage)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	fmt.Fprint(w, "data: {\"id\":\"won\",\"model\":\"M\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"only-from-B\"}}]}\n\n")
	fmt.Fprint(w, "data: {\"id\":\"won\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n")
	fmt.Fprintf(w, "data: {\"id\":\"won\",\"choices\":[],\"usage\":%s}\n\ndata: [DONE]\n\n", testUsage)
}

type failoverFixture struct {
	t            *testing.T
	s            *models.Server
	gateway      *httptest.Server
	closeGateway func()
	key          string
	modelReads   atomic.Int32 // successful upstream discovery requests, not inference POSTs
	mu           sync.Mutex
	calls        []string
	bodies       []json.RawMessage
	sockets      []string
	nodes        []*Client
	peers        []*models.Client
	finished     []string        // shadow pick (empty on other paths) after each /v1 handler returns
	requestCtx   context.Context // last /v1 request, for synchronizing downstream cancellation
}

func newFailoverFixture(t *testing.T) *failoverFixture {
	t.Helper()
	return newFailoverFixtureAt(t, ":memory:")
}

func newFailoverFixtureAt(t *testing.T, dbPath string) *failoverFixture {
	t.Helper()
	t.Chdir(t.TempDir())
	old := gwconfig.Config
	t.Cleanup(func() { gwconfig.Config = old })
	gwconfig.Config = gwconfig.Configuration{DBDriver: "sqlite", DBPath: dbPath, DBMaxOpenConns: 1, DBMaxIdleConns: 1, MaxAPIKeysPerUser: 2,
		LBA: "round-robin", RoutingDefault: service.RoutingCost, ChatFailoverMode: "enforce", ChatFailoverPercent: 100, ChatFailoverWait: true, ChatFailoverMigrate: true,
		ChatFailoverBindings: map[string]gwconfig.ChatSupplyBinding{}, AllModelInputMaxPrice: 10, AllModelOutPutMaxPrice: 10}
	f := &failoverFixture{t: t}
	f.openGateway()
	for _, id := range []string{"owner", "caller"} {
		if err := f.s.DB.Create(&models.User{ID: id, Username: id, Password: "fixture", Balance: 10}).Error; err != nil {
			t.Fatal(err)
		}
	}
	f.key = f.keyFor("caller")
	if _, err := f.s.UserPriceCapDB.Upsert("caller", "M", 3, 8, 1); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *failoverFixture) openGateway() {
	t := f.t
	t.Helper()
	// Refresh explicitly so the fixture controls inventory changes and health polls.
	gwconfig.Config.DirectBackendsEnabled = false
	f.s = models.NewServer()
	gwconfig.Config.DirectBackendsEnabled = true
	db, err := f.s.DB.DB()
	if err != nil {
		t.Fatal(err)
	}
	if err := f.s.LoadDirectBackends(); err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	r := gin.New()
	var handlers sync.WaitGroup
	r.Use(func(c *gin.Context) {
		handlers.Add(1)
		defer handlers.Done()
		if fp, ok := strings.CutPrefix(c.Request.URL.Path, "/response/"); ok {
			f.mu.Lock()
			f.sockets = append(f.sockets, fp)
			f.mu.Unlock()
		}
		if strings.HasPrefix(c.Request.URL.Path, "/v1/") {
			f.mu.Lock()
			f.requestCtx = c.Request.Context()
			f.mu.Unlock()
		}
		c.Next()
		if strings.HasPrefix(c.Request.URL.Path, "/v1/") {
			f.mu.Lock()
			f.finished = append(f.finished, c.GetString("chat_shadow_pick"))
			f.mu.Unlock()
		}
	})
	routes.SetupRoutes(r, f.s)
	gateway := httptest.NewServer(r)
	f.gateway = gateway
	f.closeGateway = sync.OnceFunc(func() {
		gateway.Close()
		handlers.Wait() // Includes hijacked registration handlers.
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	})
	t.Cleanup(f.closeGateway)
}

func (f *failoverFixture) upstream(name string, script chatScript) string {
	f.t.Helper()
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/v1/models" {
			f.modelReads.Add(1)
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"data":[{"id":"M"}]}`)
			return
		}
		if r.Method != http.MethodPost || !slices.Contains([]string{"/v1/chat/completions", "/v1/messages", "/v1/responses"}, r.URL.Path) {
			http.NotFound(w, r)
			return
		}
		var req struct {
			Model  string
			Stream bool
		}
		data, err := io.ReadAll(r.Body)
		if err != nil || json.Unmarshal(data, &req) != nil || req.Model != "M" {
			http.Error(w, "bad fixture request", 400)
			return
		}
		f.mu.Lock()
		f.calls = append(f.calls, name)
		f.bodies = append(f.bodies, data)
		f.mu.Unlock()
		r.Body = io.NopCloser(bytes.NewReader(data))
		script(w, r, req.Stream)
	}))
	f.t.Cleanup(s.Close)
	return s.URL
}

var quoteA = models.ChatPrice{IPPM: 1, OPPM: 4, CIPPM: 0.25}
var quoteB = models.ChatPrice{IPPM: 2, OPPM: 6, CIPPM: 0.5}

func binding(name string) gwconfig.ChatSupplyBinding {
	return gwconfig.ChatSupplyBinding{Provider: "deepseek", Domain: "fixture", Billing: name, Quota: name, Rate: name, Credential: name, CredentialVersion: "1", OwnerID: "owner"}
}

func (f *failoverFixture) backend(kind, name string, q models.ChatPrice, script chatScript) string {
	f.t.Helper()
	url := f.upstream(name, script)
	if kind == "direct" {
		b := &models.DirectBackend{ID: name, Name: name, BaseURL: url + "/v1", Format: "openai", Enabled: true, MaxConns: 1, Models: []*public.Model{{Name: "M", IPPM: q.IPPM, OPPM: q.OPPM, CIPPM: q.CIPPM}}}
		if err := f.s.DirectBackendDB.Save(b); err != nil {
			f.t.Fatal(err)
		}
		if err := f.s.LoadDirectBackends(); err != nil {
			f.t.Fatal(err)
		}
		gwconfig.Config.ChatFailoverBindings["direct:"+name] = binding(name)
		return "direct:" + name
	}
	f.node(name, q, []config.ProxyBackend{{Name: "proxy", Format: "openai", Enabled: true, APIKey: "fixture", BaseURL: url}})
	gwconfig.Config.ChatFailoverBindings["personal:"+name+"/proxy"] = binding(name)
	return name
}

func (f *failoverFixture) node(id string, q models.ChatPrice, proxies []config.ProxyBackend) *Client {
	f.t.Helper()
	cfg := &config.Config{LocalInferenceType: "openai", OpenAIOnly: true, StarFireHost: f.gateway.URL, RegisteredModels: []string{"M"}, ProxyBackends: proxies,
		ModelPrices: map[string]config.ModelPrice{"M": {InputPrice: q.IPPM, OutputPrice: q.OPPM, CachedInputPrice: q.CIPPM}}}
	n, err := NewClient(cfg, NewRuntime(1, 0))
	if err != nil {
		f.t.Fatal(err)
	}
	n.ID = id
	f.t.Cleanup(func() { _ = n.Close() })
	token, err := service.NewRegisterTokenService(f.s.RegisterTokenStore, f.s.UserDB).GenerateRegisterToken("owner", 60)
	if err != nil {
		f.t.Fatal(err)
	}
	if err = RegisterClient(n, f.gateway.URL, token.Token); err != nil {
		f.t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { defer close(done); n.HandleMessages() }()
	f.t.Cleanup(func() { _ = n.Close(); <-done })
	waitForInventory(f.t, "node "+id, func() bool { return f.s.GetClientByModel("M", id) != nil })
	f.nodes = append(f.nodes, n)
	f.peers = append(f.peers, f.s.GetClientByModel("M", id))
	return n
}

func (f *failoverFixture) sequence(want ...string) {
	f.t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if !slices.Equal(f.calls, want) {
		f.t.Fatalf("inference POSTs = %v, want %v", f.calls, want)
	}
}

func (f *failoverFixture) responseSockets() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.sockets)
}

func (f *failoverFixture) waitHandlers(count int) []string {
	f.t.Helper()
	var picks []string
	waitForInventory(f.t, "gateway handler completion", func() bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		picks = slices.Clone(f.finished)
		return len(picks) >= count
	})
	return picks
}

type chatLogObserver func(string)

func (observe chatLogObserver) Write(p []byte) (int, error) {
	observe(string(p))
	return len(p), nil
}

func observeChatLog(t *testing.T, observe chatLogObserver) {
	t.Helper()
	previous := log.Writer()
	log.SetOutput(io.MultiWriter(previous, observe))
	t.Cleanup(func() { log.SetOutput(previous) })
}

func requestBody(path string, stream bool) string {
	if path == "responses" {
		return fmt.Sprintf(`{"model":"M","stream":%t,"input":"hello"}`, stream)
	}
	return fmt.Sprintf(`{"model":"M","stream":%t,"messages":[{"role":"user","content":"hello"}],"max_tokens":32}`, stream)
}

func (f *failoverFixture) request(ctx context.Context, path, body, key string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, "POST", f.gateway.URL+"/v1/"+path, strings.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+key)
	return f.gateway.Client().Do(req)
}

type chatReply struct {
	status int
	body   string
	err    error
}

func (f *failoverFixture) startPost(ctx context.Context, key, path, body string) <-chan chatReply {
	done := make(chan chatReply, 1)
	go func() {
		r, err := f.request(ctx, path, body, key)
		if err != nil {
			done <- chatReply{err: err}
			return
		}
		defer r.Body.Close()
		data, err := io.ReadAll(r.Body)
		done <- chatReply{r.StatusCode, string(data), err}
	}()
	return done
}

func (f *failoverFixture) keyFor(userID string) string {
	f.t.Helper()
	key := &models.APIKey{ID: "fixture-key-" + userID, UserID: userID, Name: "fixture", Key: "fixture-token-" + userID, Prefix: "fixture-", ExpiresAt: time.Now().Add(time.Hour)}
	if err := f.s.APIKeyDB.SaveAPIKey(key); err != nil {
		f.t.Fatal(err)
	}
	return key.Key
}

func (f *failoverFixture) post(path, body string, want int) string {
	f.t.Helper()
	return f.postAs(path, body, f.key, want)
}

func (f *failoverFixture) postAs(path, body, key string, want int) string {
	f.t.Helper()
	ctx, cancel := context.WithTimeout(f.t.Context(), 5*time.Second)
	defer cancel()
	r, err := f.request(ctx, path, body, key)
	if err != nil {
		f.t.Fatal(err)
	}
	defer r.Body.Close()
	data, err := io.ReadAll(r.Body)
	if err != nil || r.StatusCode != want {
		f.t.Fatalf("%s: status=%d want=%d body=%s err=%v", path, r.StatusCode, want, data, err)
	}
	if want >= 400 && (!strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") || !json.Valid(data)) {
		f.t.Fatalf("expected JSON error, got %s %q", r.Header.Get("Content-Type"), data)
	}
	return string(data)
}

func (f *failoverFixture) ledger(winner string, rows int) {
	f.t.Helper()
	f.ledgerAt(winner, rows, quoteB)
}

func (f *failoverFixture) ledgerAt(winner string, rows int, quote models.ChatPrice) {
	f.t.Helper()
	f.expectBills(chatBill{winner, quote, rows})
}

type chatBill struct {
	winner string
	quote  models.ChatPrice
	rows   int
}

func (f *failoverFixture) expectBills(bills ...chatBill) {
	f.t.Helper()
	f.expectLedger("", true, bills...)
}

// An empty user checks the entire ledger against the fixture caller's balance.
func (f *failoverFixture) expectLedger(user string, receipted bool, bills ...chatBill) {
	f.t.Helper()
	expected := make(map[string]chatBill, len(bills))
	var rows int
	var want float64
	for _, bill := range bills {
		expected[bill.winner] = bill
		rows += bill.rows
		q := bill.quote
		want += float64(bill.rows) * (600*q.IPPM + 400*q.CIPPM + 200*q.OPPM) / 1e6
	}
	var receipts []models.ChatSettlement
	var usages []models.TokenUsage
	for _, dest := range []any{&receipts, &usages} {
		q := f.s.DB
		if user != "" {
			q = q.Where("user_id = ?", user)
		}
		if err := q.Find(dest).Error; err != nil {
			f.t.Fatal(err)
		}
	}
	if user == "" {
		user = "caller"
	}
	wantReceipts := 0
	if receipted {
		wantReceipts = rows
	}
	if len(receipts) != wantReceipts || len(usages) != rows {
		f.t.Fatalf("receipts=%v usage=%v want %d receipts, %d usages", receipts, usages, wantReceipts, rows)
	}
	byRequest := map[string]models.ChatSettlement{}
	for _, r := range receipts {
		byRequest[r.LogicalRequestID] = r
	}
	for _, u := range usages {
		r, ok := byRequest[u.RequestID]
		bill := expected[u.ClientID]
		quote := bill.quote
		cost := (600*quote.IPPM + 400*quote.CIPPM + 200*quote.OPPM) / 1e6
		if bill.rows <= 0 || u.UserID != user || u.RequestID == "" || u.Model != "M" || u.InputTokens != 1000 || u.OutputTokens != 200 || u.TotalTokens != 1200 || u.CachedTokens != 400 || u.IPPM != quote.IPPM || u.OPPM != quote.OPPM || u.CIPPM != quote.CIPPM || math.Abs(u.Cost-cost) > 1e-9 {
			f.t.Fatalf("wrong usage for %s: %+v", user, u)
		}
		if receipted && (!ok || r.BackendID != u.ClientID || r.UserID != user || r.WinningAttemptID != u.Fingerprint || u.Fingerprint == "" || u.RequestID == u.Fingerprint || r.Cost != u.Cost || u.Revenue != r.Revenue || (strings.HasPrefix(u.ClientID, "direct:") && r.Revenue != 0) || (!strings.HasPrefix(u.ClientID, "direct:") && r.Revenue != u.Cost)) {
			f.t.Fatalf("wrong winner or charge: receipt=%+v usage=%+v", r, u)
		}
		bill.rows--
		expected[u.ClientID] = bill
		delete(byRequest, u.RequestID)
	}
	balance, spent, err := f.s.UserDB.GetBalance(user)
	if err != nil || math.Abs(spent-want) > 1e-9 || math.Abs(balance-10+want) > 1e-9 {
		f.t.Fatalf("balance=%f spent=%f want cost %f, err %v", balance, spent, want, err)
	}
}

func (f *failoverFixture) released() {
	f.t.Helper()
	waitForInventory(f.t, "slot and cancel cleanup", func() bool {
		for _, b := range f.s.DirectBackendViews("M") {
			if b.ActiveConns != 0 {
				return false
			}
		}
		for _, peer := range f.peers {
			if peer.GetActiveConnections() != 0 {
				return false
			}
		}
		for _, n := range f.nodes {
			n.runtime.mu.Lock()
			active := n.runtime.active
			n.runtime.mu.Unlock()
			pending := false
			n.requestCancels.Range(func(_, _ any) bool { pending = true; return false })
			if active != 0 || pending {
				return false
			}
		}
		return true
	})
	f.mu.Lock()
	defer f.mu.Unlock()
	seen := map[string]bool{}
	for _, fp := range f.sockets {
		if fp == "" || seen[fp] || f.s.ExpectResponse(fp) == nil {
			f.t.Fatalf("duplicate or unreleased response fingerprint %q", fp)
		}
		seen[fp] = true
		f.s.DiscardResponse(fp)
	}
}

func assertAnswer(t *testing.T, path string, stream bool, body string) {
	t.Helper()
	if !stream {
		if !json.Valid([]byte(body)) || strings.Count(body, "only-from-B") != 1 {
			t.Fatalf("invalid winner response: %s", body)
		}
		return
	}
	var text string
	var terminals, stops int
	for _, line := range strings.Split(body, "\n") {
		data, ok := strings.CutPrefix(line, "data: ")
		if !ok {
			continue
		}
		if data == "[DONE]" {
			stops++
			continue
		}
		var ev struct {
			Type    string
			Delta   json.RawMessage
			Choices []struct{ Delta struct{ Content string } }
		}
		if err := json.Unmarshal([]byte(data), &ev); err != nil {
			t.Fatal(err)
		}
		switch ev.Type {
		case "response.output_text.delta":
			var delta string
			if err := json.Unmarshal(ev.Delta, &delta); err != nil {
				t.Fatal(err)
			}
			text += delta
		case "content_block_delta":
			var delta struct{ Text string }
			if err := json.Unmarshal(ev.Delta, &delta); err != nil {
				t.Fatal(err)
			}
			text += delta.Text
		case "response.completed", "message_stop":
			terminals++
		case "error", "response.failed":
			t.Fatalf("unexpected error in %s", body)
		case "":
			for _, ch := range ev.Choices {
				text += ch.Delta.Content
			}
		}
	}
	if text != "only-from-B" || path == "messages" && (terminals != 1 || stops != 0) || path == "responses" && (terminals != 1 || stops != 1) || path == "chat/completions" && stops != 1 {
		t.Fatalf("%s text=%q terminal=%d DONE=%d: %s", path, text, terminals, stops, body)
	}
}

func TestFailoverE2EMigrate(t *testing.T) {
	for _, a := range []string{"direct", "personal"} {
		for _, b := range []string{"direct", "personal"} {
			for _, path := range []string{"chat/completions", "messages", "responses"} {
				for _, stream := range []bool{false, true} {
					t.Run(fmt.Sprintf("%s-to-%s/%s/stream=%t", a, b, path, stream), func(t *testing.T) {
						f := newFailoverFixture(t)
						f.backend(a, "A", quoteA, chatHTTPError(402, `{"error":{"message":"Insufficient Balance"}}`, ""))
						winner := f.backend(b, "B", quoteB, chatSuccess)
						for i := 1; i <= 2; i++ {
							body := f.post(path, requestBody(path, stream), 200)
							assertAnswer(t, path, stream, body)
							f.ledger(winner, i)
						}

						f.sequence("A", "B", "B")
						f.released()
					})
				}
			}
		}
	}
}

func TestFailoverE2EPinnedNodeLocalFailure(t *testing.T) {
	f := newFailoverFixture(t)
	f.backend("personal", "A", quoteA, chatSuccess)
	winner := f.backend("direct", "B", quoteB, chatSuccess)
	node := f.nodes[0]
	node.runtime.setInventoryLimits(1, 1)
	if !node.runtime.tryReserve() {
		t.Fatal("failed to occupy the fixture node's only inference slot")
	}
	body := f.post("chat/completions", requestBody("chat/completions", false), 200)
	node.runtime.release()
	assertAnswer(t, "chat/completions", false, body)
	f.sequence("B")
	f.ledger(winner, 1)
	f.released()
}
