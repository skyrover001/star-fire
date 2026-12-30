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
	chatSuccessWithUsage(w, stream, testUsage)
}

func chatSuccessWithUsage(w http.ResponseWriter, stream bool, usage string) {
	writeChatAnswer(w, stream, "only-from-B", usage)
}

func writeChatAnswer(w http.ResponseWriter, stream bool, text, usage string) {
	if !stream {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"id":"won","model":"M","choices":[{"index":0,"message":{"role":"assistant","content":%q},"finish_reason":"stop"}],"usage":%s}`, text, usage)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	fmt.Fprintf(w, `data: {"id":"won","model":"M","choices":[{"index":0,"delta":{"role":"assistant","content":%q}}]}`+"\n\n", text)
	fmt.Fprint(w, "data: {\"id\":\"won\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n")
	fmt.Fprintf(w, "data: {\"id\":\"won\",\"choices\":[],\"usage\":%s}\n\ndata: [DONE]\n\n", usage)
}

type failoverFixture struct {
	t            testing.TB
	capacity     int
	s            *models.Server
	gateway      *httptest.Server
	closeGateway func()
	key          string
	headers      http.Header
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

func newFailoverFixture(t testing.TB) *failoverFixture {
	t.Helper()
	return newFailoverFixtureAt(t, fmt.Sprintf("file:gateway-%p?mode=memory&cache=shared", t))
}

func newFailoverFixtureAt(t testing.TB, dbPath string) *failoverFixture {
	t.Helper()
	t.Chdir(t.TempDir())
	old := gwconfig.Config
	t.Cleanup(func() { gwconfig.Config = old })
	gwconfig.Config = gwconfig.Configuration{DBDriver: "sqlite", DBPath: dbPath, DBMaxOpenConns: 1, DBMaxIdleConns: 1, MaxAPIKeysPerUser: 2,
		LBA: "round-robin", RoutingDefault: service.RoutingCost, ChatFailoverMode: "enforce", ChatFailoverPercent: 100, ChatFailoverWait: true, ChatFailoverMigrate: true,
		ChatFailoverBindings: map[string]gwconfig.ChatSupplyBinding{}, AllModelInputMaxPrice: 10, AllModelOutPutMaxPrice: 10}
	// Seed the actual test users before startup. Otherwise every case creates
	// two unused default accounts, dominating the race matrix with bcrypt work.
	seed, err := models.OpenDatabase()
	if err != nil {
		t.Fatal(err)
	}
	pool, err := seed.DB()
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close() // Keep the named in-memory DB alive until the gateway connects.
	if err := seed.AutoMigrate(&models.User{}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"owner", "caller"} {
		if err := seed.Create(&models.User{ID: id, Username: id, Password: "fixture", Balance: 10}).Error; err != nil {
			t.Fatal(err)
		}
	}
	f := &failoverFixture{t: t, capacity: 1}
	f.openGateway()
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

func (f *failoverFixture) backend(kind, name string, q models.ChatPrice, script chatScript, formats ...string) string {
	f.t.Helper()
	return f.backendWithModelFormats(kind, name, q, script, formats, nil)
}

func (f *failoverFixture) backendWithModelFormats(kind, name string, q models.ChatPrice, script chatScript, formats, override []string) string {
	f.t.Helper()
	url := f.upstream(name, script)
	if kind == "direct" {
		b := &models.DirectBackend{ID: name, Name: name, BaseURL: url + "/v1", Format: "openai", Formats: formats, Enabled: true, MaxConns: f.capacity, Models: []*public.Model{{Name: "M", IPPM: q.IPPM, OPPM: q.OPPM, CIPPM: q.CIPPM}}}
		b.Models[0].UpstreamFormats = public.NewChatFormats(override)
		if len(formats) != 0 || len(override) != 0 {
			b.APIKey = "fixture"
		}
		if err := f.s.DirectBackendDB.Save(b); err != nil {
			f.t.Fatal(err)
		}
		if err := f.s.LoadDirectBackends(); err != nil {
			f.t.Fatal(err)
		}
		gwconfig.Config.ChatFailoverBindings["direct:"+name] = binding(name)
		return "direct:" + name
	}
	proxy := config.ProxyBackend{Name: "proxy", Format: "openai", Formats: formats, Enabled: true, APIKey: "fixture", BaseURL: url}
	if override != nil {
		proxy.ModelFormats = map[string][]string{"M": override}
	}
	f.node(name, q, []config.ProxyBackend{proxy})
	gwconfig.Config.ChatFailoverBindings["personal:"+name+"/proxy"] = binding(name)
	return name
}

func (f *failoverFixture) node(id string, q models.ChatPrice, proxies []config.ProxyBackend) *Client {
	f.t.Helper()
	cfg := &config.Config{LocalInferenceType: "openai", OpenAIOnly: true, StarFireHost: f.gateway.URL, RegisteredModels: []string{"M"}, ProxyBackends: proxies,
		ModelPrices: map[string]config.ModelPrice{"M": {InputPrice: q.IPPM, OutputPrice: q.OPPM, CachedInputPrice: q.CIPPM}}}
	n, err := NewClient(cfg, NewRuntime(f.capacity, 0))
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
	if f.headers != nil {
		req.Header = f.headers.Clone()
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

func assertAnswer(t testing.TB, path string, stream bool, body string) {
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

func newAffinityFixture(t testing.TB) *failoverFixture {
	f := newFailoverFixture(t)
	gwconfig.Config.DirectAffinityEnabled = true
	gwconfig.Config.AffinityLeaseSec = 60
	gwconfig.Config.AffinityMinHitRate = 0.2
	gwconfig.Config.AffinityMissK = 3
	gwconfig.Config.RoutingDefault = "stability"
	f.s.Affinity = models.NewMemoryAffinityStore(time.Hour, time.Minute, 100)
	t.Cleanup(f.s.Affinity.Close)
	return f
}

func TestUnifiedAffinitySessionScope(t *testing.T) {
	f := newAffinityFixture(t)
	f.backend("direct", "A", quoteA, chatSuccess)
	const path = "chat/completions"
	for _, tc := range []struct {
		system, key string
		sessions    int
	}{
		{"a", "", 1}, {"b", "", 2}, {"a", "first", 3}, {"b", "first", 3}, {"b", "second", 4},
	} {
		body := fmt.Sprintf(`{"model":"M","prompt_cache_key":%q,"messages":[{"role":"system","content":%q},{"role":"user","content":"hi"}]}`, tc.key, tc.system)
		assertAnswer(t, path, false, f.post(path, body, 200))
		if got := f.s.Affinity.Len(); got != tc.sessions {
			t.Errorf("system=%s key=%s sessions=%d, want %d", tc.system, tc.key, got, tc.sessions)
		}
	}
}

func TestUnifiedAffinityDirectPreview(t *testing.T) {
	f := newAffinityFixture(t)
	a := f.backend("direct", "A", quoteA, chatSuccess)
	b := f.backend("direct", "B", quoteB, chatSuccess)
	overCap := quoteA
	overCap.CIPPM = 2
	f.backend("direct", "C", overCap, chatSuccess)
	const path = "chat/completions"
	const sessions = 12
	post := func(i int) {
		body := fmt.Sprintf(`{"model":"M","prompt_cache_key":"thread-%d","messages":[{"role":"user","content":"hi"}]}`, i)
		assertAnswer(t, path, false, f.post(path, body, 200))
	}
	gwconfig.Config.ChatFailoverMode = "shadow"
	for i := range sessions {
		post(i)
	}
	picks := f.waitHandlers(sessions)
	if f.s.Affinity.Len() != 0 || !slices.Contains(picks, a) || !slices.Contains(picks, b) {
		t.Fatalf("shadow bindings=%d predictions=%v", f.s.Affinity.Len(), picks)
	}
	gwconfig.Config.ChatFailoverMode = "enforce"
	for i := range sessions {
		post(i)
	}
	f.waitHandlers(2 * sessions)
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.calls) != 2*sessions || slices.Contains(f.calls, "C") {
		t.Fatalf("extra or over-cap dispatch: %v", f.calls)
	}
	for i, prediction := range picks {
		if actual := "direct:" + f.calls[sessions+i]; actual != prediction {
			t.Errorf("session %d: preview=%s, dispatched=%s", i, prediction, actual)
		}
	}
}

func TestUnifiedAffinityMeasuredMisses(t *testing.T) {
	const path = "chat/completions"
	const miss = `{"cached_tokens":0}`
	samples := []struct {
		details string
		ema     float64
	}{
		{`{"cached_tokens":400}`, .4}, {miss, .32}, {`{}`, .32}, {`{"cached_tokens":null}`, .32},
		{`{"audio_tokens":1}`, .32}, {miss, .256}, {miss, .2048},
	}
	for _, kind := range []string{"direct", "personal"} {
		t.Run(kind, func(t *testing.T) {
			f := newAffinityFixture(t)
			var calls atomic.Int32
			f.backend(kind, "A", quoteA, func(w http.ResponseWriter, _ *http.Request, stream bool) {
				sample := samples[calls.Add(1)-1]
				chatSuccessWithUsage(w, stream, strings.Replace(testUsage, `{"cached_tokens":400}`, sample.details, 1))
			})
			var rate func() float64
			if kind == "direct" {
				rate = f.s.PickDirect("M", "caller", nil).GetCacheHitEMA
			} else {
				rate = f.peers[0].GetCacheHitEMA
			}
			for i, sample := range samples {
				stream := i%2 == 1
				assertAnswer(t, path, stream, f.post(path, requestBody(path, stream), 200))
				f.waitHandlers(i + 1)
				if got := rate(); math.Abs(got-sample.ema) > 1e-9 {
					t.Fatalf("turn %d: EMA=%v, want %v", i, got, sample.ema)
				}
				if (f.s.Affinity.Len() == 0) != (i == len(samples)-1) {
					t.Fatalf("binding must expire only on the third measured miss, turn %d", i)
				}
			}
			f.released()
		})
	}
}

func TestUnifiedAffinityAnthropicUsage(t *testing.T) {
	for _, unified := range []bool{false, true} {
		t.Run(fmt.Sprintf("unified=%t", unified), func(t *testing.T) {
			f := newAffinityFixture(t)
			gwconfig.Config.DirectAffinityEnabled = unified
			url := f.upstream("A", func(w http.ResponseWriter, r *http.Request, stream bool) {
				if r.URL.Path != "/v1/messages" {
					http.Error(w, "expected native Messages upstream", 400)
					return
				}
				const usage = `{"input_tokens":10,"cache_creation_input_tokens":30,"cache_read_input_tokens":60,"output_tokens":1}`
				if !stream {
					w.Header().Set("Content-Type", "application/json")
					fmt.Fprintf(w, `{"type":"message","role":"assistant","model":"M","id":"msg_1","content":[{"type":"text","text":"only-from-B"}],"stop_reason":"end_turn","usage":%s}`, usage)
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				for _, ev := range []string{
					`{"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"M","content":[],"usage":` + usage + `}}`,
					`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
					`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"only-from-B"}}`,
					`{"type":"content_block_stop","index":0}`,
					`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":1}}`,
					`{"type":"message_stop"}`,
				} {
					fmt.Fprintf(w, "data: %s\n\n", ev)
				}
			})
			node := f.node("A", quoteA, []config.ProxyBackend{{Name: "proxy", Format: "anthropic", Enabled: true, BaseURL: url, APIKey: "fixture"}})
			desktop := f.attachDesktop(node)
			gwconfig.Config.ChatFailoverBindings["personal:A/proxy"] = binding("A")
			cost := (10*quoteA.IPPM + 90*quoteA.CIPPM + quoteA.OPPM) / 1e6
			var count int
			for _, path := range []string{"messages", "chat/completions", "responses"} {
				for _, stream := range []bool{false, true} {
					body := f.post(path, requestBody(path, stream), 200)
					assertAnswer(t, path, stream, body)
					count++
					f.waitHandlers(count)
					if path == "messages" {
						if !strings.Contains(body, `"input_tokens":10,`) || !strings.Contains(body, `"cache_creation_input_tokens":30`) || !strings.Contains(body, `"cache_read_input_tokens":60`) {
							t.Fatalf("native usage changed: %s", body)
						}
					} else {
						input := `"input_tokens":100`
						if path == "chat/completions" {
							input = `"prompt_tokens":100`
						}
						if !strings.Contains(body, input) || !strings.Contains(body, `"total_tokens":101`) || !strings.Contains(body, `"cached_tokens":60`) {
							t.Fatalf("wrong translated usage: %s", body)
						}
					}
					notice := nextDesktopNotice(t, desktop)
					if notice.Type != public.INCOME || notice.Model != "M" || notice.Amount != fmt.Sprintf("%.8f", cost) || notice.Usage.Total != 101 || notice.Usage.Cached != 90 {
						t.Fatalf("wrong Anthropic income notification: %+v", notice)
					}
					assertNoExtraDesktopNotice(t, f.peers[0], desktop)
					if math.Abs(f.peers[0].GetCacheHitEMA()-.6) > 1e-9 {
						t.Fatalf("cache feedback counted writes: %v", f.peers[0].GetCacheHitEMA())
					}
				}
			}
			f.sequence("A", "A", "A", "A", "A", "A")
			var usages []models.TokenUsage
			var receipts []models.ChatSettlement
			if err := f.s.DB.Find(&usages).Error; err != nil {
				t.Fatal(err)
			}
			if err := f.s.DB.Find(&receipts).Error; err != nil {
				t.Fatal(err)
			}
			if len(usages) != count || len(receipts) != count {
				t.Fatalf("%d completed requests, %d usages, %d receipts", count, len(usages), len(receipts))
			}
			byRequest := make(map[string]models.ChatSettlement, count)
			for _, r := range receipts {
				byRequest[r.LogicalRequestID] = r
			}
			for _, u := range usages {
				r, ok := byRequest[u.RequestID]
				if !ok || u.ClientID != "A" || u.UserID != "caller" || u.InputTokens != 100 || u.CachedTokens != 90 || u.OutputTokens != 1 || u.TotalTokens != 101 ||
					math.Abs(u.Cost-cost) > 1e-9 || u.Revenue != u.Cost || r.BackendID != u.ClientID || r.WinningAttemptID != u.Fingerprint || r.Cost != u.Cost || r.Revenue != u.Revenue {
					t.Fatalf("wrong Anthropic charge: usage=%+v receipt=%+v", u, r)
				}
				delete(byRequest, u.RequestID)
			}
			balance, spent, err := f.s.UserDB.GetBalance("caller")
			want := float64(count) * cost
			if err != nil || math.Abs(spent-want) > 1e-9 || math.Abs(balance-(10-want)) > 1e-9 {
				t.Fatalf("balance=%f spent=%f want cost %f, err %v", balance, spent, want, err)
			}
			f.released()
		})
	}
}

func TestUnifiedAffinityReplicaCache(t *testing.T) {
	const path = "chat/completions"
	for _, tc := range []struct {
		name      string
		replicas  int
		wantReads int
	}{{"round-robin", 2, 36000}, {"sticky", 1, 45000}} {
		t.Run(tc.name, func(t *testing.T) {
			f := newAffinityFixture(t)
			// Each replica caches only its own previous prompt. One turn represents 1000 tokens.
			type message struct{ Role, Content string }
			prefixes := make([][]message, tc.replicas)
			var next int
			var mu sync.Mutex
			a := f.backend("direct", "A", quoteA, func(w http.ResponseWriter, r *http.Request, stream bool) {
				var req struct {
					Key      string `json:"prompt_cache_key"`
					Messages []message
				}
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Key != "thread-A" || len(req.Messages) == 0 {
					http.Error(w, "missing session key or messages", 400)
					return
				}
				mu.Lock()
				previous := prefixes[next]
				prefixes[next] = req.Messages
				next = (next + 1) % len(prefixes)
				mu.Unlock()
				input, reads := (len(req.Messages)+1)/2*1000, 0
				if len(previous) <= len(req.Messages) && slices.Equal(previous, req.Messages[:len(previous)]) {
					reads = (len(previous) + 1) / 2 * 1000
				}
				usage := fmt.Sprintf(`{"prompt_tokens":%d,"completion_tokens":200,"total_tokens":%d,"prompt_tokens_details":{"cached_tokens":%d}}`, input, input+200, reads)
				chatSuccessWithUsage(w, stream, usage)
			})
			messages := `{"role":"user","content":"hello"}`
			for i := range 10 {
				if i == 1 {
					f.updateDirect("A", func(b *models.DirectBackend) { b.Priority = 2 })
					f.backend("direct", "B", quoteB, chatSuccess)
				}
				stream := i%2 == 1
				body := fmt.Sprintf(`{"model":"M","stream":%t,"prompt_cache_key":"thread-A","messages":[%s]}`, stream, messages)
				assertAnswer(t, path, stream, f.post(path, body, 200))
				f.waitHandlers(i + 1)
				messages += `,{"role":"assistant","content":"only-from-B"},{"role":"user","content":"continue"}`
			}
			f.sequence("A", "A", "A", "A", "A", "A", "A", "A", "A", "A")
			stats := f.s.Affinity.Stats()
			var usages []models.TokenUsage
			var receipts []models.ChatSettlement
			if err := f.s.DB.Order("id").Find(&usages).Error; err != nil {
				t.Fatal(err)
			}
			if err := f.s.DB.Find(&receipts).Error; err != nil {
				t.Fatal(err)
			}
			if stats.SuccessfulHits != 9 || len(usages) != 10 || len(receipts) != 10 {
				t.Fatalf("gateway hits=%d usage rows=%d receipts=%d", stats.SuccessfulHits, len(usages), len(receipts))
			}
			byRequest := make(map[string]models.ChatSettlement, len(receipts))
			for _, r := range receipts {
				byRequest[r.LogicalRequestID] = r
			}
			var inputs, reads int
			var wantSpent float64
			for i, u := range usages {
				turn := i + 1
				input, cached := turn*1000, max(0, turn-tc.replicas)*1000
				cost := (float64(input-cached)*quoteA.IPPM + float64(cached)*quoteA.CIPPM + 200*quoteA.OPPM) / 1e6
				if u.ClientID != a || u.UserID != "caller" || u.Model != "M" || u.RequestType != "chat" ||
					u.InputTokens != input || u.OutputTokens != 200 || u.CachedTokens != cached || u.TotalTokens != input+200 ||
					u.IPPM != quoteA.IPPM || u.OPPM != quoteA.OPPM || u.CIPPM != quoteA.CIPPM || u.Revenue != 0 || math.Abs(u.Cost-cost) > 1e-9 {
					t.Fatalf("turn %d: usage=%+v, want %d cached tokens and cost %f", turn, u, cached, cost)
				}
				r, ok := byRequest[u.RequestID]
				if !ok || u.RequestID == "" || u.Fingerprint == "" || u.RequestID == u.Fingerprint || r.WinningAttemptID != u.Fingerprint ||
					r.BackendID != a || r.UserID != u.UserID || r.Model != u.Model || r.Cost != u.Cost || r.Revenue != 0 {
					t.Fatalf("turn %d: receipt=%+v usage=%+v", turn, r, u)
				}
				delete(byRequest, u.RequestID)
				inputs += u.InputTokens
				reads += u.CachedTokens
				wantSpent += cost
			}
			balance, spent, err := f.s.UserDB.GetBalance("caller")
			if err != nil || math.Abs(spent-wantSpent) > 1e-9 || math.Abs(balance-(10-wantSpent)) > 1e-9 {
				t.Fatalf("balance=%f spent=%f want cost %f, err %v", balance, spent, wantSpent, err)
			}
			if inputs != 55000 || reads != tc.wantReads {
				t.Fatalf("replica cache reads=%d/%d, want %d/55000", reads, inputs, tc.wantReads)
			}
			f.released()
		})
	}
}

func TestUnifiedAffinityDirectDiversion(t *testing.T) {
	f := newAffinityFixture(t)
	const path = "chat/completions"
	post := func() { assertAnswer(t, path, false, f.post(path, requestBody(path, false), 200)) }
	f.backend("direct", "B", quoteB, chatSuccess)
	post()
	f.updateDirect("B", func(b *models.DirectBackend) { b.MaxConns, b.Priority = 10, 2 })
	f.backend("direct", "A", quoteA, chatSuccess)
	post()
	b := f.s.PickDirect("M", "caller", map[string]bool{"direct:A": true})
	if b == nil {
		t.Fatal("missing Direct B")
	}
	for range 9 {
		b.IncrActive()
	}
	post()
	for range 9 {
		b.DecrActive()
	}
	post()
	f.updateDirect("B", func(b *models.DirectBackend) { b.APIKey = "rotated" })
	post()
	f.sequence("B", "B", "A", "B", "A")
	f.released()
}

func TestUnifiedAffinityRollback(t *testing.T) {
	f := newAffinityFixture(t)
	const path = "chat/completions"
	post := func(turn int) {
		t.Helper()
		assertAnswer(t, path, false, f.post(path, requestBody(path, false), 200))
		f.waitHandlers(turn)
	}
	var calls atomic.Int32
	a := f.backend("direct", "A", quoteA, func(w http.ResponseWriter, r *http.Request, stream bool) {
		if calls.Add(1) == 2 {
			chatHTTPError(429, `{}`, "30")(w, r, stream)
			return
		}
		chatSuccess(w, r, stream)
	})
	post(1)
	b := f.backend("direct", "B", quoteB, chatSuccess)
	f.updateDirect("B", func(b *models.DirectBackend) { b.Priority = 2 })
	post(2)
	c := f.backend("direct", "C", quoteA, chatSuccess)
	gwconfig.Config.DirectAffinityEnabled = false
	post(3)
	gwconfig.Config.DirectAffinityEnabled = true
	post(4)
	f.sequence("A", "A", "B", "C", "B")
	f.expectBills(chatBill{a, quoteA, 1}, chatBill{b, quoteB, 2}, chatBill{c, quoteA, 1})
	if got := f.s.Affinity.Stats(); got != (models.AffinityStats{Hits: 2, TemporaryFallbacks: 2}) {
		t.Fatalf("rollback touched the unified binding: %+v", got)
	}
	f.released()
}

func TestUnifiedAffinityFallbackEligibility(t *testing.T) {
	const path = "chat/completions"
	for _, scenario := range []string{"cache-cap", "full", "cooling", "rotated", "failed"} {
		t.Run(scenario, func(t *testing.T) {
			f := newAffinityFixture(t)
			post := func(turn int) {
				t.Helper()
				assertAnswer(t, path, false, f.post(path, requestBody(path, false), 200))
				f.waitHandlers(turn)
			}
			var primary, backup atomic.Int32
			a := f.backend("direct", "A", quoteA, func(w http.ResponseWriter, r *http.Request, stream bool) {
				if primary.Add(1) == 2 {
					chatHTTPError(429, `{"error":{"code":"rate_limit_exceeded"}}`, "30")(w, r, stream)
					return
				}
				chatSuccess(w, r, stream)
			})
			post(1)
			b := f.backend("direct", "B", quoteB, func(w http.ResponseWriter, r *http.Request, stream bool) {
				if scenario == "failed" && backup.Add(1) == 2 {
					chatHTTPError(503, `{}`, "30")(w, r, stream)
					return
				}
				chatSuccess(w, r, stream)
			})
			f.updateDirect("B", func(b *models.DirectBackend) { b.Priority = 2 })
			post(2)
			c := f.backend("direct", "C", quoteA, chatSuccess)
			var held *models.DirectBackend
			switch scenario {
			case "cache-cap":
				if _, err := f.s.UserPriceCapDB.Upsert("caller", "M", 3, 8, quoteA.CIPPM); err != nil {
					t.Fatal(err)
				}
			case "full":
				held = f.s.PickDirect("M", "caller", map[string]bool{a: true, c: true})
				if held == nil || held.ID != "B" {
					t.Fatal("missing B")
				}
				held.IncrActive()
			case "cooling":
				scope, _ := (models.ChatCandidate{Binding: binding("B")}).Scope("rate", "M")
				now := time.Now()
				if err := f.s.CoolChat(t.Context(), scope, "rate_limited", now, now.Add(time.Minute), false); err != nil {
					t.Fatal(err)
				}
			case "rotated":
				f.updateDirect("B", func(b *models.DirectBackend) { b.APIKey = "fixture-new" })
			}
			post(3)
			if held != nil {
				held.DecrActive()
			}
			f.updateDirect("C", func(c *models.DirectBackend) { c.Priority = 3 })
			f.backend("direct", "D", quoteA, chatSuccess)
			post(4)
			if scenario == "failed" {
				f.sequence("A", "A", "B", "B", "C", "C")
			} else {
				f.sequence("A", "A", "B", "C", "C")
			}
			f.expectBills(chatBill{a, quoteA, 1}, chatBill{b, quoteB, 1}, chatBill{c, quoteA, 2})
			if got := f.s.Affinity.Stats(); got != (models.AffinityStats{Hits: 3, TemporaryFallbacks: 3}) {
				t.Fatalf("unexpected fallback feedback: %+v", got)
			}
			f.released()
		})
	}
}

func TestUnifiedAffinityRebinding(t *testing.T) {
	for _, tc := range []struct {
		name         string
		status       int
		after        string
		wait, rebind bool
	}{
		{"short-rate", 429, "1", true, false},
		{"temporary-rate", 429, "2", false, false},
		{"long-rate", 429, "120", false, true},
		{"server-retry-after", 503, "120", false, false},
		{"weak-auth", 401, "", false, false},
		{"balance", 402, "", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newAffinityFixture(t)
			var calls atomic.Int32
			a := f.backend("direct", "A", quoteA, func(w http.ResponseWriter, req *http.Request, stream bool) {
				if calls.Add(1) == 2 {
					chatHTTPError(tc.status, `{"error":{"message":"unavailable"}}`, tc.after)(w, req, stream)
					return
				}
				chatSuccess(w, req, stream)
			})
			b := f.backend("personal", "B", quoteB, chatSuccess)
			const path = "chat/completions"
			for i := range 2 {
				assertAnswer(t, path, false, f.post(path, requestBody(path, false), 200))
				f.waitHandlers(i + 1)
			}
			stats := f.s.Affinity.Stats()
			if tc.wait {
				if stats != (models.AffinityStats{Hits: 1, SuccessfulHits: 1, Recoveries: 1}) {
					t.Fatalf("same-request retry did not restore A: %+v", stats)
				}
				f.sequence("A", "A", "A")
				f.ledgerAt(a, 2, quoteA)
			} else {
				f.sequence("A", "A", "B")
				f.expectBills(chatBill{a, quoteA, 1}, chatBill{b, quoteB, 1})
			}
			if (stats.Rebinds == 1) != tc.rebind {
				t.Fatalf("unexpected affinity migration: %+v", stats)
			}
			f.released()
		})
	}
}

func TestUnifiedAffinityLatePrimary(t *testing.T) {
	f := newAffinityFixture(t)
	const path = "chat/completions"
	body := requestBody(path, false)
	late, enteredA, finishA := holdFirst(chatSuccess)
	defer finishA()
	backup, enteredB, finishB := holdFirst(chatSuccess)
	defer finishB()
	var calls atomic.Int32
	a := f.backend("direct", "A", quoteA, func(w http.ResponseWriter, r *http.Request, stream bool) {
		switch calls.Add(1) {
		case 1:
			chatSuccess(w, r, stream)
		case 2:
			late(w, r, stream)
		default:
			chatHTTPError(429, `{}`, "30")(w, r, stream)
		}
	})
	f.updateDirect("A", func(b *models.DirectBackend) { b.MaxConns = 2 })
	assertAnswer(t, path, false, f.post(path, body, 200))
	f.waitHandlers(1)
	b := f.backend("direct", "B", quoteB, backup)
	f.updateDirect("B", func(b *models.DirectBackend) { b.Priority = 2 })
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	old := f.startPost(ctx, f.key, path, body)
	awaitInference(t, ctx, enteredA)
	handoff := f.startPost(ctx, f.key, path, body)
	awaitInference(t, ctx, enteredB)
	// The first request finishes after the 429 but before B confirms the handoff.
	for i, done := range []<-chan chatReply{old, handoff} {
		if i == 0 {
			finishA()
		} else {
			finishB()
		}
		got := <-done
		if got.err != nil || got.status != 200 {
			t.Fatalf("request %d: %+v", i, got)
		}
		assertAnswer(t, path, false, got.body)
		f.waitHandlers(i + 2)
	}
	f.backend("direct", "C", quoteA, chatSuccess)
	assertAnswer(t, path, false, f.post(path, body, 200))
	f.waitHandlers(4)
	f.sequence("A", "A", "A", "B", "B")
	f.expectBills(chatBill{a, quoteA, 2}, chatBill{b, quoteB, 2})
	if got := f.s.Affinity.Stats(); got != (models.AffinityStats{Hits: 3, TemporaryFallbacks: 2}) {
		t.Fatalf("late success counted as recovery: %+v", got)
	}
	f.released()
}

func TestUnifiedAffinityHandoff(t *testing.T) {
	for _, tc := range []struct {
		name, path, primary, backup string
		promote                     bool
	}{
		{"recover", "messages", "direct", "personal", false},
		{"promote", "responses", "personal", "direct", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newAffinityFixture(t)
			gwconfig.Config.ChatFailoverWait = false
			var calls atomic.Int32
			a := f.backend(tc.primary, "A", quoteA, func(w http.ResponseWriter, r *http.Request, stream bool) {
				n := calls.Add(1)
				switch {
				case n == 2:
					chatHTTPError(429, `{"error":{"code":"rate_limit_exceeded"}}`, "2")(w, r, stream)
				case tc.promote && n == 3:
					chatHTTPError(429, `{"error":{"code":"rate_limit_exceeded"}}`, "0")(w, r, stream)
				default:
					chatSuccess(w, r, stream)
				}
			})
			turn := 0
			post := func(stream bool) {
				t.Helper()
				assertAnswer(t, tc.path, stream, f.post(tc.path, requestBody(tc.path, stream), 200))
				turn++
				f.waitHandlers(turn)
			}
			post(false)
			b := f.backend(tc.backup, "B", quoteB, chatSuccess)
			if tc.backup == "direct" {
				f.updateDirect("B", func(b *models.DirectBackend) { b.Priority = 2 })
			}
			post(true)
			f.assertAdmitted(time.Now(), a)
			f.backend("direct", "C", quoteA, chatSuccess)
			post(false)
			f.sequence("A", "A", "B", "B")
			if got := f.s.Affinity.Stats(); got != (models.AffinityStats{Hits: 2, TemporaryFallbacks: 2}) {
				t.Fatalf("one rate limit must retain A and reuse B: %+v", got)
			}
			time.Sleep(2 * time.Second)
			post(true)
			if tc.promote {
				post(false) // A is eligible again, but B now owns the session.
				f.sequence("A", "A", "B", "B", "A", "B", "B")
				f.expectBills(chatBill{a, quoteA, 1}, chatBill{b, quoteB, 4})
				if got := f.s.Affinity.Stats(); got != (models.AffinityStats{Hits: 2, TemporaryFallbacks: 1, Rebinds: 1, Promotions: 1, SuccessfulHits: 1}) {
					t.Fatalf("B was not promoted after the second rate limit: %+v", got)
				}
			} else {
				f.sequence("A", "A", "B", "B", "A")
				f.expectBills(chatBill{a, quoteA, 2}, chatBill{b, quoteB, 2})
				if got := f.s.Affinity.Stats(); got != (models.AffinityStats{Hits: 1, Recoveries: 1, SuccessfulHits: 1}) {
					t.Fatalf("A did not recover its session: %+v", got)
				}
			}
			f.released()
		})
	}
}

func TestUnifiedAffinityDeploymentHandoff(t *testing.T) {
	f := newAffinityFixture(t)
	gwconfig.Config.ChatFailoverWait = false
	var calls atomic.Int32
	a := f.backend("direct", "A", quoteA, func(w http.ResponseWriter, r *http.Request, stream bool) {
		if calls.Add(1) == 2 {
			chatHTTPError(http.StatusNotFound, "not found", "")(w, r, stream)
			return
		}
		chatSuccess(w, r, stream)
	})
	const path = "chat/completions"
	const body = `{"model":"M","prompt_cache_key":"codex-thread","messages":[{"role":"user","content":"hello"}],"max_tokens":32}`
	post := func(turn int) {
		t.Helper()
		assertAnswer(t, path, false, f.post(path, body, http.StatusOK))
		f.waitHandlers(turn)
	}
	post(1)
	b := f.backend("direct", "B", quoteB, chatSuccess)
	post(2)
	post(3)
	f.sequence("A", "A", "B", "B")
	f.expectBills(chatBill{a, quoteA, 1}, chatBill{b, quoteB, 2})
	if got := f.s.Affinity.Stats(); got != (models.AffinityStats{Hits: 2, TemporaryFallbacks: 2}) {
		t.Fatalf("failed pinned route did not hand off smoothly: %+v", got)
	}
	f.released()
}

func TestUnifiedAffinityAcrossTurns(t *testing.T) {
	f := newAffinityFixture(t)
	f.backend("personal", "A", quoteA, chatSuccess)
	const path = "chat/completions"
	assertAnswer(t, path, false, f.post(path, requestBody(path, false), 200))
	f.backend("direct", "B", quoteB, chatSuccess)
	const follow = `{"model":"M","messages":[{"role":"user","content":"hello"},{"role":"assistant","content":"only-from-B"},{"role":"user","content":"continue"}]}`
	assertAnswer(t, path, false, f.post(path, follow, 200))
	assertAnswer(t, path, false, f.post(path, strings.Replace(follow, "hello", "new session", 1), 200))
	f.sequence("A", "A", "B")
	if f.s.Affinity.Len() != 2 {
		t.Fatal("expected separate personal and direct bindings")
	}
	f.released()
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
