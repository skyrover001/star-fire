package client

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"star-fire/api/client_handlers"
	"star-fire/client/internal/config"
	gatewayconfig "star-fire/config"
	"star-fire/internal/models"
	"star-fire/internal/service"
	"star-fire/pkg/public"
)

func waitForInventory(t testing.TB, description string, ready func() bool) {
	t.Helper()
	deadline := time.Now().Add(4 * time.Second)
	for !ready() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", description)
		}
		time.Sleep(time.Millisecond)
	}
}

// Wait for the real gateway to receive a PONG matching this ping, independently of its periodic timer.
func inventoryHeartbeat(t *testing.T, peer *models.Client) {
	t.Helper()
	stamp := time.Now().Add(-200 * time.Millisecond).UnixMilli()
	waitForInventory(t, "previous PONG", func() bool { return peer.StartPing(stamp) })
	err := peer.SendControl(public.WSMessage{Type: public.KEEPALIVE, Content: public.PPMessage{
		Type: public.PING, Timestamp: strconv.FormatInt(stamp, 10),
	}})
	if err != nil {
		t.Fatal(err)
	}
	waitForInventory(t, "timestamp-matched PONG", func() bool { return atomic.LoadInt64(&peer.LastPingTime) != stamp })
}

func TestDesktopSwitchServesBothSourcesOnOneRegistration(t *testing.T) {
	t.Chdir(t.TempDir()) // OpenDatabase creates ./data even for an in-memory database.
	oldConfig := gatewayconfig.Config
	t.Cleanup(func() { gatewayconfig.Config = oldConfig })
	gatewayconfig.Config = gatewayconfig.Configuration{DBDriver: "sqlite", DBPath: ":memory:", DBMaxOpenConns: 1,
		DBMaxIdleConns: 1, LBA: "round-robin", RoutingDefault: service.RoutingStability}
	gateway := models.NewServer()
	db, err := gateway.DB.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	for _, id := range []string{"owner", "requester"} {
		if err := gateway.DB.Create(&models.User{ID: id, Username: id, Password: "fixture", Balance: 1000}).Error; err != nil {
			t.Fatal(err)
		}
	}
	tokens := service.NewRegisterTokenService(gateway.RegisterTokenStore, gateway.UserDB)
	handler := client_handlers.NewClientHandler(gateway, tokens)
	var registrations atomic.Int32
	var controlHandlers sync.WaitGroup
	router := gin.New()
	requireNodeAgent := func(c *gin.Context) {
		if c.Request.UserAgent() != "StarFireClient/1.0" {
			t.Errorf("unexpected node User-Agent on %s: %q", c.FullPath(), c.Request.UserAgent())
			c.AbortWithStatus(http.StatusForbidden)
		}
	}
	router.GET("/register/:id", requireNodeAgent, func(c *gin.Context) {
		controlHandlers.Add(1)
		defer controlHandlers.Done()
		registrations.Add(1)
		handler.RegisterClient(c)
	})
	router.GET("/response/:fingerprint", requireNodeAgent, func(c *gin.Context) {
		if c.GetHeader("X-Registration-Token") != "" {
			t.Error("response socket received registration credentials")
		}
		handler.ResponseClient(c)
	})
	router.Use(func(c *gin.Context) { c.Set("user_id", "requester") })
	router.POST("/v1/chat/completions", func(c *gin.Context) { service.HandleChatRequest(c, gateway) })
	router.POST("/v1/messages", func(c *gin.Context) { service.HandleMultiFormatChatRequest(c, gateway, public.FormatAnthropic) })
	router.POST("/v1/responses", func(c *gin.Context) { service.HandleMultiFormatChatRequest(c, gateway, public.FormatResponses) })
	server := httptest.NewServer(router)
	t.Cleanup(server.Close)

	for _, start := range []string{"openai", "ollama"} {
		t.Run(start, func(t *testing.T) {
			var localOnline, holdProbe atomic.Bool
			var localProbes atomic.Int32
			started, resume := make(chan struct{}), make(chan struct{})
			release := sync.OnceFunc(func() { close(resume) })
			defer release()
			localOnline.Store(start == "ollama")
			const schema = `{"type":"object","properties":{"id":{"type":"integer","enum":[9007199254740993]}}}`
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/api/tags":
					localProbes.Add(1)
					if !localOnline.Load() {
						http.Error(w, "Ollama offline", http.StatusServiceUnavailable)
						return
					}
					if holdProbe.CompareAndSwap(true, false) {
						close(started)
						select {
						case <-resume:
						case <-r.Context().Done():
							return
						}
					}
					fallthrough
				case "/api/ps":
					fmt.Fprint(w, `{"models":[{"name":"local","digest":"d1"},{"name":"shared","digest":"d2"}]}`)
				case "/api/show":
					fmt.Fprint(w, `{"capabilities":["completion"]}`)
				case "/v1/models":
					fmt.Fprint(w, `{"data":[{"id":"remote"},{"id":"shared"},{"id":"native-msg"},{"id":"native-resp"}]}`)
				default:
					var request struct {
						Model  string
						Format json.RawMessage
					}
					if r.Method != http.MethodPost || json.NewDecoder(r.Body).Decode(&request) != nil {
						http.Error(w, "expected inference request", http.StatusBadRequest)
						return
					}
					switch r.URL.Path {
					case "/api/chat":
						if start == "openai" && string(request.Format) != schema {
							t.Errorf("lost Responses schema at Ollama: %s", request.Format)
						}
						fmt.Fprintf(w, `{"model":%q,"message":{"role":"assistant","content":%q},"done":true}`, request.Model, "via-ollama-"+request.Model)
					case "/v1/chat/completions":
						fmt.Fprintf(w, `{"model":%q,"choices":[{"index":0,"message":{"role":"assistant","content":%q},"finish_reason":"stop"}]}`, request.Model, "via-openai-"+request.Model)
					case "/v1/messages":
						fmt.Fprintf(w, `{"id":"msg1","type":"message","model":%q,"role":"assistant","content":[{"type":"text","text":%q}],"stop_reason":"end_turn"}`, request.Model, "via-anthropic-"+request.Model)
					case "/v1/responses":
						fmt.Fprintf(w, `{"id":"resp1","object":"response","status":"completed","model":%q,"output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":%q}]}]}`, request.Model, "via-responses-"+request.Model)
					default:
						http.NotFound(w, r)
					}
				}
			}))
			t.Cleanup(upstream.Close)
			proxies := []config.ProxyBackend{}
			for _, format := range []string{"openai", "anthropic", "responses"} {
				proxies = append(proxies, config.ProxyBackend{Name: format, Format: format, BaseURL: upstream.URL, APIKey: "fixture", Enabled: true})
			}
			listener, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = listener.Close() })
			original, added := "remote", "local"
			if start == "ollama" {
				original, added = added, original
			}
			cfg := &config.Config{DesktopInventory: true, LocalInferenceType: start, OpenAIOnly: start == "openai", OllamaHost: upstream.URL,
				APPPort: listener.Addr().(*net.TCPAddr).Port, StarFireHost: server.URL, RegisteredModels: []string{original},
				ModelPrices: map[string]config.ModelPrice{original: {Engine: start}}, ProxyBackends: proxies}
			node, err := NewClient(cfg, NewRuntime(0, 0))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = node.Close() })
			_ = listener.SetDeadline(time.Now().Add(4 * time.Second))
			desktop, err := listener.Accept()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = desktop.Close() })
			before := registrations.Load()
			token, err := tokens.GenerateRegisterToken("owner", 60)
			if err != nil {
				t.Fatal(err)
			}
			if err := RegisterClient(node, server.URL, token.Token); err != nil {
				t.Fatal(err)
			}
			done := make(chan struct{})
			go func() { defer close(done); node.HandleMessages() }()
			t.Cleanup(func() { _ = node.Close(); <-done; controlHandlers.Wait() })
			waitForInventory(t, "original route", func() bool { return gateway.GetClientByModel(original, node.ID) != nil })
			peer := gateway.GetClientByModel(original, node.ID)
			owners := map[string]string{"remote": "openai", "local": "ollama", "shared": "openai", "native-msg": "anthropic", "native-resp": "responses"}
			expectRoutes := func(names ...string) {
				t.Helper()
				waitForInventory(t, fmt.Sprintf("gateway inventory %v", names), func() bool {
					if len(peer.ModelsSnapshot()) != len(names) {
						return false
					}
					for _, name := range names {
						m := peer.ModelSnapshot(name)
						if m == nil || m.Engine != owners[name] || gateway.GetClientByModel(name, node.ID) != peer {
							return false
						}
					}
					return true
				})
			}
			publish := func(names ...string) {
				t.Helper()
				rows := make([]ModelPriceMessage, 0, len(names))
				for _, name := range names {
					rows = append(rows, ModelPriceMessage{Model: name, Engine: owners[name]})
				}
				body, err := json.Marshal(map[string]any{"type": "registration_inventory", "data": map[string]any{
					"engine": "all", "ollama_host": upstream.URL, "ollama_capacity": 0, "max_connections": 0, "models": rows, "proxy_backends": proxies,
				}})
				if err != nil {
					t.Fatal(err)
				}
				_ = desktop.SetWriteDeadline(time.Now().Add(4 * time.Second))
				if _, err := desktop.Write(append(binary.BigEndian.AppendUint32(nil, uint32(len(body))), body...)); err != nil {
					t.Fatal(err)
				}
			}
			infer := func(name string) {
				t.Helper()
				path, body := "/v1/chat/completions", fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":"hi"}]}`, name)
				switch owners[name] {
				case "ollama":
					if start == "openai" {
						path, body = "/v1/responses", fmt.Sprintf(`{"model":%q,"input":"hi","text":{"format":{"type":"json_schema","name":"answer","schema":%s}}}`, name, schema)
					}
				case "anthropic":
					path, body = "/v1/messages", fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":"hi"}],"max_tokens":10}`, name)
				case "responses":
					path, body = "/v1/responses", fmt.Sprintf(`{"model":%q,"input":"hi"}`, name)
				}
				caller := http.Client{Timeout: 4 * time.Second}
				resp, err := caller.Post(server.URL+path, "application/json", strings.NewReader(body))
				if err != nil {
					t.Fatal(err)
				}
				defer resp.Body.Close()
				data, err := io.ReadAll(resp.Body)
				if err != nil || resp.StatusCode != http.StatusOK || !strings.Contains(string(data), "via-"+owners[name]+"-"+name) {
					t.Fatalf("%s %s: status %d, body %s, err %v", path, name, resp.StatusCode, data, err)
				}
			}

			expectRoutes(original)
			infer(original)
			if start == "openai" && localProbes.Load() != 0 {
				t.Fatal("a proxy-only start probed Ollama")
			}
			publish("local", "remote", "shared", "native-msg", "native-resp")
			if start == "openai" {
				expectRoutes("remote", "shared", "native-msg", "native-resp")
				infer(original)
				if n, err := gateway.UpdateModelPrice("owner", "shared", 1, 2, 0); err != nil || n != 1 {
					t.Fatalf("update shared model price: %d, %v", n, err)
				}
				waitForInventory(t, "node price update", func() bool {
					for _, m := range node.modelsSnapshot() {
						if m.Name == "shared" && m.IPPM == 1 {
							return true
						}
					}
					return false
				})
				holdProbe.Store(true)
				localOnline.Store(true)
				inventoryHeartbeat(t, peer)
				select {
				case <-started:
				case <-time.After(4 * time.Second):
					t.Fatal("heartbeat did not discover late Ollama")
				}
				inventoryHeartbeat(t, peer)
				infer(original) // Both control replies and inference must work with the probe still blocked.
				release()
			}
			expectRoutes("local", "remote", "shared", "native-msg", "native-resp")
			for _, name := range []string{original, added, "shared", "native-msg", "native-resp"} {
				infer(name)
			}
			publish(added)
			expectRoutes(added)
			inventoryHeartbeat(t, peer)
			infer(added)
			if gateway.GetClientByModel(original, node.ID) != nil || registrations.Load()-before != 1 {
				t.Fatalf("withdrawn route %q returned or node registered again", original)
			}
		})
	}
}
