//go:build failover_e2e

package client

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"star-fire/client/internal/config"
	gwconfig "star-fire/config"
	"star-fire/internal/models"
	"star-fire/internal/service"
	"star-fire/pkg/public"
)

func TestFailoverE2EUpdateModelPrice(t *testing.T) {
	f := newFailoverFixture(t)
	f.backend("personal", "node", quoteA, chatSuccess)
	n, peer := f.nodes[0], f.peers[0]
	old := peer.ModelSnapshot("M")
	if len(old.Routes) != 1 {
		t.Fatalf("initial routes = %+v", old.Routes)
	}
	pin := old.Routes[0]
	reads := f.modelReads.Load()
	update := func() public.ChatRoute {
		t.Helper()
		if count, err := f.s.UpdateModelPrice("owner", "M", quoteB.IPPM, quoteB.OPPM, quoteB.CIPPM); err != nil || count != 1 {
			t.Fatalf("price publication: updated=%d err=%v", count, err)
		}
		live := peer.ModelSnapshot("M")
		if len(live.Routes) != 1 || live.IPPM != quoteB.IPPM || live.OPPM != quoteB.OPPM || live.CIPPM != quoteB.CIPPM || live.Routes[0] != n.modelsSnapshot()[0].Routes[0] {
			t.Fatalf("gateway returned before node inventory was published: %+v", live)
		}
		return live.Routes[0]
	}
	current := update()
	if current.ID != pin.ID || current.Generation == pin.Generation || old.Routes[0] != pin || old.IPPM != quoteA.IPPM {
		t.Fatalf("old snapshot=%+v, current route=%+v", old, current)
	}
	// Dispatch immediately, without a test-driven refresh or a heartbeat.
	const path = "chat/completions"
	assertAnswer(t, path, false, f.post(path, requestBody(path, false), 200))
	f.sequence("node")
	f.ledgerAt(n.ID, 1, quoteB)
	saved, err := f.s.ClientDB.GetClient(n.ID)
	if err != nil {
		t.Fatal(err)
	}
	if m := saved.ModelSnapshot("M"); m == nil || len(m.Routes) != 1 || m.Routes[0] != current || m.IPPM != quoteB.IPPM || m.OPPM != quoteB.OPPM || m.CIPPM != quoteB.CIPPM {
		t.Fatalf("persisted inventory = %+v", m)
	}
	if update() != current || f.modelReads.Load() != reads {
		t.Fatal("price publication triggered discovery or rotated an unchanged pin")
	}
	f.released()
}

func TestFailoverE2EPinnedEngine(t *testing.T) {
	const path = "chat/completions"
	for _, scenario := range []string{"independent", "shared-quota", "generation-changed", "control-disconnected"} {
		t.Run(scenario, func(t *testing.T) {
			f := newFailoverFixture(t)
			failure := chatHTTPError(402, `{"error":{"code":"insufficient_balance"}}`, "")
			if scenario == "shared-quota" {
				failure = chatHTTPError(429, `{"error":{"message":"week allocated quota exceeded"}}`, "3600")
			}
			script, entered, release := holdFirst(failure)
			defer release()
			n := f.node("node", quoteA, []config.ProxyBackend{
				{Name: "a", Format: "openai", Enabled: true, BaseURL: f.upstream("A", script), APIKey: "fixture-a"},
				{Name: "b", Format: "openai", Enabled: true, BaseURL: f.upstream("B", chatSuccess), APIKey: "fixture-b"},
			})
			for _, id := range []string{"a", "b"} {
				b := binding(id)
				if scenario == "shared-quota" {
					b.Provider, b.Quota = "coding_plan", "shared"
				}
				gwconfig.Config.ChatFailoverBindings["personal:node/"+id] = b
			}
			if scenario == "control-disconnected" {
				f.backend("direct", "C", quoteB, chatSuccess)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			done := f.startPost(ctx, f.key, path, requestBody(path, false))
			awaitInference(t, ctx, entered)
			peer := f.peers[0]
			switch scenario {
			case "generation-changed":
				n.SetModelPrice("openai", quoteA.IPPM, quoteA.OPPM, .5, "M")
				n.pushModelUpdate()
				waitForInventory(t, "updated node quote", func() bool { return peer.ModelSnapshot("M").CIPPM == .5 })
			case "control-disconnected":
				peer.CloseControl()
				waitForInventory(t, "node removed", func() bool { return f.s.GetClientByModel("M", n.ID) == nil })
			}
			release()
			got := <-done
			if got.err != nil {
				t.Fatal(got.err)
			}
			wantSockets := 1
			switch scenario {
			case "independent", "control-disconnected":
				if got.status != 200 {
					t.Fatalf("status=%d, body=%s", got.status, got.body)
				}
				assertAnswer(t, path, false, got.body)
				if scenario == "independent" {
					wantSockets = 2
					f.sequence("A", "B")
					f.ledgerAt(n.ID, 1, quoteA)
					var r models.ChatSettlement
					if err := f.s.DB.Take(&r).Error; err != nil {
						t.Fatal(err)
					}
					sockets := f.responseSockets()
					if len(sockets) != 2 || r.WinningAttemptID != sockets[1] || sockets[0] == sockets[1] {
						t.Fatalf("winner=%s response sockets=%v", r.WinningAttemptID, sockets)
					}
				} else {
					f.sequence("A", "C")
					f.ledger("direct:C", 1)
				}
			default:
				if got.status != 503 {
					t.Fatalf("status=%d, body=%s", got.status, got.body)
				}
				assertPublicError(t, got.body, path, "no_available_backend")
				f.sequence("A")
				f.ledger("", 0)
			}
			if sockets := f.responseSockets(); len(sockets) != wantSockets {
				t.Fatalf("response sockets=%v, want %d", sockets, wantSockets)
			}
			f.released()
		})
	}
}

// Frozen pre-pin registration and dispatch shapes. The legacy node makes a real
// inference POST and returns only the original string MODEL_ERROR envelope.
func (f *failoverFixture) legacyNode(id, upstream string) {
	t := f.t
	t.Helper()
	token, err := service.NewRegisterTokenService(f.s.RegisterTokenStore, f.s.UserDB).GenerateRegisterToken("owner", 60)
	if err != nil {
		t.Fatal(err)
	}
	base := "ws" + strings.TrimPrefix(f.gateway.URL, "http")
	conn, _, err := websocket.DefaultDialer.Dial(base+"/register/"+id, http.Header{"X-Registration-Token": {token.Token}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	register := fmt.Sprintf(`{"type":"register","fingerprint":"","content":{"id":%q,"models":[{"name":"M","engine":"openai","ippm":1,"oppm":4,"cippm":0.25}],"max_connections":1}}`, id)
	if err := conn.WriteMessage(websocket.TextMessage, []byte(register)); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			var msg struct {
				Type, Fingerprint string
				Content           json.RawMessage
				Pin               json.RawMessage `json:"target_route_id"`
				Generation        json.RawMessage `json:"target_generation"`
			}
			if err := conn.ReadJSON(&msg); err != nil {
				return
			}
			if msg.Type != "message" {
				continue
			}
			if msg.Pin != nil || msg.Generation != nil || msg.Fingerprint == "" {
				t.Errorf("invalid legacy dispatch %s: pin=%s gen=%s", msg.Fingerprint, msg.Pin, msg.Generation)
				return
			}
			ws, _, err := websocket.DefaultDialer.Dial(base+"/response/"+msg.Fingerprint, nil)
			if err == nil {
				err = func() error {
					defer ws.Close()
					r, err := f.gateway.Client().Post(upstream+"/v1/chat/completions", "application/json", strings.NewReader(string(msg.Content)))
					if err != nil {
						return err
					}
					defer r.Body.Close()
					body, err := io.ReadAll(r.Body)
					if err != nil {
						return err
					}
					return ws.WriteJSON(map[string]string{"type": "model_error", "content": fmt.Sprintf("API error: status=%d, body=%s", r.StatusCode, body), "fingerprint": msg.Fingerprint})
				}()
			}
			if err != nil {
				t.Errorf("legacy inference: %v", err)
				return
			}
		}
	}()
	t.Cleanup(func() { _ = conn.Close(); <-done })
	waitForInventory(t, "legacy registration", func() bool { return f.s.GetClientByModel("M", id) != nil })
	f.peers = append(f.peers, f.s.GetClientByModel("M", id))
}

func TestFailoverE2ENodeCompatibility(t *testing.T) {
	const path = "chat/completions"
	for _, tc := range []struct {
		name             string
		all, independent bool
	}{
		{"legacy-independent", true, true}, {"legacy-shared", true, false}, {"legacy-unverified-engines", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFailoverFixture(t)
			f.legacyNode("old", f.upstream("A", chatHTTPError(402, `{"error":{"code":"insufficient_balance","message":"fixture-private"}}`, "")))
			a := binding("A")
			a.AllEngines = tc.all
			gwconfig.Config.ChatFailoverBindings["personal:old"] = a
			b := f.backend("direct", "B", quoteB, chatSuccess)
			if !tc.independent {
				shared := binding("B")
				shared.Billing = a.Billing
				gwconfig.Config.ChatFailoverBindings[b] = shared
			}
			if tc.all && tc.independent {
				assertAnswer(t, path, false, f.post(path, requestBody(path, false), 200))
				f.sequence("A", "B")
				f.ledger(b, 1)
			} else {
				assertPublicError(t, f.post(path, requestBody(path, false), 503), path, "no_available_backend")
				f.sequence("A")
				f.ledger("", 0)
			}
			var rows int64
			if err := f.s.DB.Model(&models.ChatIsolation{}).Count(&rows).Error; err != nil || rows != 0 {
				t.Fatalf("legacy evidence created durable isolation: rows=%d err=%v", rows, err)
			}
			f.released()
		})
	}

	for _, protocol := range []string{"sdk", "raw", "anthropic", "responses"} {
		t.Run("legacy-reader/"+protocol, func(t *testing.T) {
			f := newFailoverFixture(t)
			const fp = "legacy-gateway-attempt"
			// The old gateway decodes content as text and ignores all v1 evidence.
			type legacyError struct{ Type, Content, Fingerprint string }
			result := make(chan []legacyError, 1)
			reader := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/response/"+fp {
					http.NotFound(w, r)
					return
				}
				var upgrade websocket.Upgrader
				ws, err := upgrade.Upgrade(w, r, nil)
				if err != nil {
					t.Error(err)
					return
				}
				defer ws.Close()
				_ = ws.SetReadDeadline(time.Now().Add(4 * time.Second))
				var frames []legacyError
				for {
					var frame legacyError
					if err := ws.ReadJSON(&frame); err != nil {
						break
					}
					frames = append(frames, frame)
				}
				result <- frames
			}))
			t.Cleanup(reader.Close)
			format := protocol
			if protocol == "sdk" || protocol == "raw" {
				format = "openai"
			}
			url := f.upstream("A", chatHTTPError(429, `{"error":{"code":"rate_limit_exceeded","message":"fixture-private"}}`, "7"))
			n, err := NewClient(&config.Config{StarFireHost: reader.URL, LocalInferenceType: "openai", OpenAIOnly: true, RegisteredModels: []string{"M"}, ProxyBackends: []config.ProxyBackend{{Name: "a", Enabled: true, Format: format, BaseURL: url, APIKey: "fixture"}}}, nil)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = n.Close() })
			content := requestBody(path, false)
			if protocol == "raw" {
				content = strings.TrimSuffix(content, "}") + `,"raw_body":` + content + `}`
			} else if protocol == "responses" {
				content = requestBody("responses", false)
			}
			wire := fmt.Sprintf(`{"type":"message","content":%s,"fingerprint":%q,"format":%q}`, content, fp, format)
			var dispatch public.WSMessage
			if err := json.Unmarshal([]byte(wire), &dispatch); err != nil {
				t.Fatal(err)
			}
			n.handleChatMessage(dispatch)
			select {
			case frames := <-result:
				if len(frames) != 1 || frames[0].Type != "model_error" || frames[0].Fingerprint != fp || !strings.Contains(frames[0].Content, "429") || strings.Contains(frames[0].Content, "fixture-private") {
					t.Fatalf("legacy reader: %+v", frames)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("legacy reader did not finish")
			}
			f.sequence("A")
		})
	}
}
