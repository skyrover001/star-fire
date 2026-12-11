package client

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"star-fire/client/internal/config"
	"star-fire/client/internal/inference"
	"star-fire/internal/models"
	"star-fire/internal/service"
	"star-fire/pkg/public"

	"github.com/gorilla/websocket"
	openaiapi "github.com/sashabaranov/go-openai"
)

type fakeEngine struct {
	name   string
	models []*public.Model
}

func TestDesktopSplitPoolUpdate(t *testing.T) {
	node, desktop := net.Pipe()
	defer desktop.Close()
	defer node.Close()
	client := &Client{ctx: t.Context(), runtime: NewRuntime(4, 4)}
	done := make(chan struct{})
	go func() { defer close(done); _ = client.receiveTCPMessages(node) }()
	body := []byte(`{"type":"max_connections","data":{"max_connections":2}}`)
	header := binary.BigEndian.AppendUint32(nil, uint32(len(body)))
	_ = desktop.SetWriteDeadline(time.Now().Add(2 * time.Second))
	for _, piece := range [][]byte{header[:1], header[1:3], header[3:], body[:5], body[5:]} {
		if _, err := desktop.Write(piece); err != nil {
			t.Fatal(err)
		}
	}
	_ = desktop.Close()
	<-done
	if got := client.runtime.limit(); got != 2 {
		t.Fatalf("pool after a fragmented frame = %d, want 2", got)
	}
}

func TestDesktopInventoryUpdatesOccupiedPool(t *testing.T) {
	pool := NewRuntime(6, 0)
	c := &Client{ctx: t.Context(), cfg: &config.Config{DesktopInventory: true}, runtime: pool}
	if !pool.tryReserve() {
		t.Fatal("could not start initial proxy request")
	}
	defer pool.release()
	c.handleTCPMessage([]byte(`{"type":"registration_inventory","data":{"engine":"all","ollama_host":"http://localhost:11435","ollama_capacity":1,"max_connections":6,"models":[],"proxy_backends":[]}}`))
	if pool.limit() != 1 || pool.tryReserve() {
		t.Fatal("managed capacity must include the request already in flight")
	}
	c.handleTCPMessage([]byte(`{"type":"registration_inventory","data":{"engine":"openai","ollama_host":"","ollama_capacity":0,"max_connections":3,"models":[],"proxy_backends":[]}}`))
	if pool.limit() != 3 || !pool.tryReserve() {
		t.Fatal("proxy-only inventory did not restore the requested pool size")
	}
	pool.release()
}

func TestConcurrentDesktopNotifications(t *testing.T) {
	node, desktop := net.Pipe()
	defer desktop.Close()
	defer node.Close()
	client := &Client{desktopConn: node}
	const count = 16
	errs := make(chan error, count)
	want := map[string]bool{}
	for i := range count {
		msg := fmt.Sprintf("notification-%02d", i)
		want[msg] = true
		go func() { errs <- client.sendToTCPServer([]byte(msg)) }()
	}
	_ = desktop.SetReadDeadline(time.Now().Add(3 * time.Second))
	for range count {
		var size uint32
		if err := binary.Read(desktop, binary.BigEndian, &size); err != nil || size != uint32(len("notification-00")) {
			t.Fatalf("invalid frame size %d, err %v", size, err)
		}
		body := make([]byte, size)
		if _, err := io.ReadFull(desktop, body); err != nil || !want[string(body)] {
			t.Fatalf("interleaved or duplicate frame %q, err %v", body, err)
		}
		delete(want, string(body))
	}
	for range count {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
}

func TestDesktopReconnectReplaysPoolWhileIdle(t *testing.T) {
	listener, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	ctx, cancel := context.WithCancel(t.Context())
	client := &Client{ctx: ctx, cancel: cancel, runtime: NewRuntime(4, 4)}
	client.startDesktopConnection(listener.Addr().(*net.TCPAddr).Port)
	defer client.Close()
	for _, limit := range []int{2, 3} {
		_ = listener.SetDeadline(time.Now().Add(5 * time.Second))
		conn, err := listener.Accept()
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		body := fmt.Appendf(nil, `{"type":"max_connections","data":{"max_connections":%d}}`, limit)
		if _, err := conn.Write(append(binary.BigEndian.AppendUint32(nil, uint32(len(body))), body...)); err != nil {
			t.Fatal(err)
		}
		deadline := time.Now().Add(2 * time.Second)
		for client.runtime.limit() != limit {
			if time.Now().After(deadline) {
				t.Fatalf("replayed pool = %d, want %d", client.runtime.limit(), limit)
			}
			time.Sleep(time.Millisecond)
		}
		if limit == 2 {
			_ = conn.Close()
		} else {
			// Leave the reader blocked on a partial header during shutdown.
			if _, err := conn.Write([]byte{0}); err != nil {
				t.Fatal(err)
			}
			if err := client.Close(); err != nil {
				t.Fatal(err)
			}
			if err := client.sendToTCPServer([]byte("late")); err == nil {
				t.Fatal("notification sent after shutdown")
			}
		}
	}
}

type concurrentFakeEngine struct {
	fakeEngine
	active    int
	maxActive int
	mu        sync.Mutex
}

func (engine *concurrentFakeEngine) ListModels(ctx context.Context, cfg *config.Config) ([]*public.Model, error) {
	engine.mu.Lock()
	engine.active++
	if engine.active > engine.maxActive {
		engine.maxActive = engine.active
	}
	engine.mu.Unlock()
	time.Sleep(10 * time.Millisecond)
	models, err := engine.fakeEngine.ListModels(ctx, cfg)
	engine.mu.Lock()
	engine.active--
	engine.mu.Unlock()
	return models, err
}

func (engine *fakeEngine) Name() string                                     { return engine.name }
func (engine *fakeEngine) Format() string                                   { return "openai" }
func (engine *fakeEngine) Initialize(context.Context, *config.Config) error { return nil }
func (engine *fakeEngine) ListModels(context.Context, *config.Config) ([]*public.Model, error) {
	models := make([]*public.Model, 0, len(engine.models))
	for _, model := range engine.models {
		copy := *model
		models = append(models, &copy)
	}
	return models, nil
}
func (engine *fakeEngine) SupportsModel(modelName string, _ *config.Config) bool {
	for _, model := range engine.models {
		if model.Name == modelName {
			return true
		}
	}
	return false
}
func (engine *fakeEngine) HandleChat(context.Context, string, *public.ExtendedChatRequest, *websocket.Conn) error {
	return nil
}
func (engine *fakeEngine) HandleEmbedding(context.Context, string, *openaiapi.EmbeddingRequest, *websocket.Conn) error {
	return nil
}
func (engine *fakeEngine) SupportsEmbedding(string) bool { return false }

type embeddingProbe struct {
	fakeEngine
	embedding bool
}

func (e *embeddingProbe) SupportsEmbedding(string) bool { return e.embedding }
func (e *embeddingProbe) HandleEmbedding(_ context.Context, fp string, _ *openaiapi.EmbeddingRequest, conn *websocket.Conn) error {
	return conn.WriteJSON(public.WSMessage{Type: public.EMBEDDING_RESPONSE, FingerPrint: fp, Content: e.name})
}

func TestEmbeddingDispatchRequiresModelAndCapability(t *testing.T) {
	frames := make(chan public.WSMessage, 2)
	upgrader := websocket.Upgrader{}
	h := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
		var frame public.WSMessage
		if err := conn.ReadJSON(&frame); err != nil {
			t.Error(err)
		}
		frames <- frame
	}))
	defer h.Close()
	shared := []*public.Model{{Name: "shared"}}
	c := &Client{ctx: t.Context(), cfg: &config.Config{RegisteredModels: []string{"shared"}}, starFireHost: h.URL, routingRR: map[modelRoute]int{}, engines: []inference.Engine{
		&embeddingProbe{fakeEngine{name: "completion", models: shared}, false},
		&embeddingProbe{fakeEngine{name: "other-model"}, true},
		&embeddingProbe{fakeEngine{name: "embedding", models: shared}, true},
	}}
	if err := c.refreshModels(); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"shared", "missing"} {
		c.handleEmbeddingMessage(public.WSMessage{FingerPrint: name, Content: map[string]string{"model": name, "input": "hello"}})
		select {
		case f := <-frames:
			if f.FingerPrint != name || name == "shared" && (f.Type != public.EMBEDDING_RESPONSE || f.Content != "embedding") || name == "missing" && f.Type != public.MODEL_ERROR {
				t.Errorf("dispatch for %s: %+v", name, f)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("no embedding response frame")
		}
	}
}

func TestHandleMessagesReconnectUpdatesTokenAndKeepsConnection(t *testing.T) {
	upgrader := websocket.Upgrader{}
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		conn, err := upgrader.Upgrade(writer, request, nil)
		if err != nil {
			t.Errorf("upgrade websocket: %v", err)
			return
		}
		defer conn.Close()
		if err := conn.WriteJSON(public.WSMessage{Type: public.RECONNECT, FingerPrint: "new-token"}); err != nil {
			t.Errorf("write reconnect: %v", err)
		}
		if err := conn.WriteJSON(public.WSMessage{Type: public.CLOSE, Content: "test complete"}); err != nil {
			t.Errorf("write close: %v", err)
		}
	}))
	defer server.Close()

	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
	if err != nil {
		t.Fatalf("dial websocket: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cfg := &config.Config{JoinToken: "old-token"}
	client := &Client{controlConn: conn, ctx: ctx, cfg: cfg}

	client.HandleMessages()
	if cfg.JoinToken != "new-token" {
		t.Fatalf("expected updated token, got %q", cfg.JoinToken)
	}
}

func TestPushModelUpdateUsesUnixMilliseconds(t *testing.T) {
	upgrader := websocket.Upgrader{}
	messages := make(chan public.WSMessage, 1)
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		conn, err := upgrader.Upgrade(writer, request, nil)
		if err != nil {
			t.Errorf("upgrade websocket: %v", err)
			return
		}
		defer conn.Close()
		var message public.WSMessage
		if err := conn.ReadJSON(&message); err != nil {
			t.Errorf("read model update: %v", err)
			return
		}
		messages <- message
	}))
	defer server.Close()

	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
	if err != nil {
		t.Fatalf("dial websocket: %v", err)
	}
	client := &Client{controlConn: conn}
	client.pushModelUpdate()

	message := <-messages
	data, err := json.Marshal(message.Content)
	if err != nil {
		t.Fatalf("marshal message content: %v", err)
	}
	var pong public.PPMessage
	if err := json.Unmarshal(data, &pong); err != nil {
		t.Fatalf("unmarshal pong: %v", err)
	}
	timestamp, err := strconv.ParseInt(pong.Timestamp, 10, 64)
	if err != nil {
		t.Fatalf("parse timestamp: %v", err)
	}
	if difference := time.Now().UnixMilli() - timestamp; difference < 0 || difference > 1000 {
		t.Fatalf("timestamp is not current Unix milliseconds: %d (difference %dms)", timestamp, difference)
	}
}

func TestHandleAbortCancelsOnlyMatchingRequest(t *testing.T) {
	fingerprint := "request-to-cancel"
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	otherCtx, otherCancel := context.WithCancel(t.Context())
	defer otherCancel()
	client := &Client{}
	other := &Client{}
	client.requestCancels.Store(fingerprint, cancel)
	other.requestCancels.Store(fingerprint, otherCancel)
	client.handleAbort(fingerprint)

	select {
	case <-ctx.Done():
	case <-time.After(time.Second):
		t.Fatal("matching request was not cancelled")
	}
	if otherCtx.Err() != nil {
		t.Fatal("abort cancelled a different client's request")
	}
	if _, exists := client.requestCancels.Load(fingerprint); !exists {
		t.Fatal("abort removed the request before its worker exited")
	}
}

type waitingChatEngine struct {
	fakeEngine
	started chan context.Context
}

func (e *waitingChatEngine) HandleChat(ctx context.Context, _ string, _ *public.ExtendedChatRequest, _ *websocket.Conn) error {
	e.started <- ctx
	<-ctx.Done()
	return ctx.Err()
}

func TestChatInferenceLifetime(t *testing.T) {
	for _, tc := range []struct {
		name        string
		stream      bool
		closeSocket bool
	}{
		{"stream-abort", true, false}, {"stream-socket-close", true, true}, {"non-stream-abort", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var trace strings.Builder
			previous := log.Writer()
			log.SetOutput(&trace)
			defer log.SetOutput(previous)
			accepted := make(chan *websocket.Conn, 1)
			upgrader := websocket.Upgrader{}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				conn, err := upgrader.Upgrade(w, r, nil)
				if err != nil {
					t.Error(err)
					return
				}
				accepted <- conn
			}))
			defer server.Close()
			parent, cancel := context.WithCancel(t.Context())
			defer cancel()
			engine := &waitingChatEngine{started: make(chan context.Context, 1)}
			client := &Client{ctx: parent, starFireHost: server.URL, runtime: NewRuntime(1, 1),
				modelEngines: map[string][]inference.Engine{"chat": {engine}}, routingRR: map[modelRoute]int{},
			}
			wait, stop := context.WithTimeout(t.Context(), 5*time.Second)
			defer stop()
			client.handleChatMessage(public.WSMessage{FingerPrint: tc.name, Content: map[string]any{"model": "chat", "stream": tc.stream}})
			var conn *websocket.Conn
			select {
			case conn = <-accepted:
				defer conn.Close()
			case <-wait.Done():
				t.Fatal("response socket did not connect")
			}
			select {
			case ctx := <-engine.started:
				deadline, bounded := ctx.Deadline()
				if bounded == tc.stream || bounded && (time.Until(deadline) <= 0 || time.Until(deadline) > public.CHAT_MAX_TIME*time.Second) {
					t.Fatalf("stream=%t, inference deadline=%v", tc.stream, deadline)
				}
			case <-wait.Done():
				t.Fatal("inference did not start")
			}
			if tc.closeSocket {
				_ = conn.Close()
			} else {
				client.handleAbort(tc.name)
			}
			for {
				if _, active := client.requestCancels.Load(tc.name); !active {
					break
				}
				select {
				case <-wait.Done():
					t.Fatal("cancelled inference worker still active")
				case <-time.After(time.Millisecond):
				}
			}
			if !client.runtime.tryReserve() {
				t.Fatal("cancelled inference still holds the slot")
			}
			client.runtime.release()
			log.SetOutput(previous)
			text := trace.String()
			cause := "abort_received"
			if tc.closeSocket {
				cause = "response_ws_read_return"
			}
			prefix := "side=node fp=" + tc.name + " event="
			observed := strings.Index(text, prefix+cause+" ")
			cancelled := strings.Index(text, prefix+"inference_cancel reason="+cause)
			closed := strings.Index(text, prefix+"response_ws_close ")
			if observed < 0 || cancelled < observed || closed < cancelled {
				t.Fatalf("unexpected cancellation order:\n%s", text)
			}
		})
	}
}

func TestMergeModelPricesPreservesExistingAndPricesNewModelsFromConfig(t *testing.T) {
	existing := []*public.Model{{
		Name: "existing", Engine: "ollama", IPPM: 1.25, OPPM: 2.5, CIPPM: 0.5,
	}}
	discovered := []*public.Model{
		{Name: "existing", Engine: "ollama", IPPM: 99, OPPM: 99, CIPPM: 99},
		{Name: "configured", Engine: "openai", IPPM: 99, OPPM: 99, CIPPM: 99},
		{Name: "defaulted", Engine: "openai", IPPM: 99, OPPM: 99, CIPPM: 99},
	}
	cfg := &config.Config{
		InputTokenPricePerMillion:       3.8,
		OutputTokenPricePerMillion:      8.3,
		CachedInputTokenPricePerMillion: 1.0,
		ModelPrices: map[string]config.ModelPrice{
			"configured": {InputPrice: 4.1, OutputPrice: 9.2, CachedInputPrice: 1.1},
		},
		RegisteredModels: []string{"existing", "configured", "defaulted"},
	}

	merged := mergeModelPrices(existing, discovered, cfg)
	assertPrice := func(index int, ippm, oppm, cippm float64) {
		t.Helper()
		model := merged[index]
		if model.IPPM != ippm || model.OPPM != oppm || model.CIPPM != cippm {
			t.Fatalf("model %s prices: got %.2f/%.2f/%.2f, want %.2f/%.2f/%.2f",
				model.Name, model.IPPM, model.OPPM, model.CIPPM, ippm, oppm, cippm)
		}
	}
	assertPrice(0, 1.25, 2.5, 0.5)
	assertPrice(1, 4.1, 9.2, 1.1)
	assertPrice(2, 3.8, 8.3, 1.0)
}

func TestMergeModelPricesAppliesChangedConfiguredPrice(t *testing.T) {
	existing := []*public.Model{{
		Name: "deepseek-v4-pro", Engine: "openai", IPPM: 2, OPPM: 8.3, CIPPM: 0.02,
	}}
	discovered := []*public.Model{{Name: "deepseek-v4-pro", Engine: "openai"}}
	cfg := &config.Config{ModelPrices: map[string]config.ModelPrice{
		"deepseek-v4-pro": {
			Engine: "openai", InputPrice: 2, OutputPrice: 4, CachedInputPrice: 0.02,
		},
	}}

	merged := mergeModelPrices(existing, discovered, cfg)
	if len(merged) != 1 || merged[0].IPPM != 2 || merged[0].OPPM != 4 || merged[0].CIPPM != 0.02 {
		t.Fatalf("configured price was not applied: %+v", merged)
	}
}

func TestHandleModelPriceUpdateUpdatesModelsAndConfig(t *testing.T) {
	cfg := &config.Config{ModelPrices: map[string]config.ModelPrice{"shared": {Engine: "openai"}}}
	client := &Client{
		cfg: cfg,
		Models: []*public.Model{
			{Name: "shared", Engine: "ollama", IPPM: 1},
			{Name: "shared", Engine: "openai", IPPM: 2},
			{Name: "other", Engine: "ollama", IPPM: 3},
		},
	}
	client.handleModelPriceUpdate(public.WSMessage{
		Content: public.ModelPriceUpdate{Model: "shared", IPPM: 4.2, OPPM: 8.4, CIPPM: 1.2},
	})

	models := client.modelsSnapshot()
	for _, model := range models[:2] {
		if model.IPPM != 4.2 || model.OPPM != 8.4 || model.CIPPM != 1.2 {
			t.Fatalf("model %s/%s did not receive update: %+v", model.Engine, model.Name, model)
		}
	}
	if models[2].IPPM != 3 {
		t.Fatalf("unrelated model price changed: %+v", models[2])
	}
	price := cfg.ModelPrices["shared"]
	if price.Engine != "openai" || price.InputPrice != 4.2 || price.OutputPrice != 8.4 || price.CachedInputPrice != 1.2 {
		t.Fatalf("config price not updated: %+v", price)
	}
}

func TestDuplicateBackendModelsAreCanonicalAndRoundRobinRouted(t *testing.T) {
	backendA := &fakeEngine{name: "backend-a", models: []*public.Model{{Name: "shared-model", Engine: "openai"}}}
	backendB := &fakeEngine{name: "backend-b", models: []*public.Model{{Name: "shared-model", Engine: "openai"}}}
	client := &Client{
		ctx:       context.Background(),
		cfg:       &config.Config{ModelPrices: map[string]config.ModelPrice{}, RegisteredModels: []string{"shared-model"}},
		engines:   []inference.Engine{backendA, backendB},
		routingRR: map[modelRoute]int{},
	}

	if err := client.refreshModels(); err != nil {
		t.Fatalf("refresh models: %v", err)
	}
	if got := len(client.modelsSnapshot()); got != 1 {
		t.Fatalf("canonical models: got %d, want 1", got)
	}

	want := []inference.Engine{backendA, backendB, backendA}
	for index, expected := range want {
		got, err := client.findEngine(modelRoute{model: "shared-model"})
		if err != nil {
			t.Fatalf("route %d: %v", index, err)
		}
		if got != expected {
			t.Fatalf("route %d: got %s, want %s", index, got.Name(), expected.Name())
		}
	}
}

func TestRefreshModelsRegistersOnlySelectedModels(t *testing.T) {
	engine := &fakeEngine{name: "openai", models: []*public.Model{
		{Name: "selected", Engine: "openai"},
		{Name: "not-selected", Engine: "openai"},
	}}
	client := &Client{
		ctx: context.Background(), cfg: &config.Config{
			RegisteredModels: []string{"selected"}, ModelPrices: map[string]config.ModelPrice{},
		},
		engines: []inference.Engine{engine}, routingRR: map[modelRoute]int{},
	}

	if err := client.refreshModels(); err != nil {
		t.Fatalf("refresh models: %v", err)
	}
	models := client.modelsSnapshot()
	if len(models) != 1 || models[0].Name != "selected" {
		t.Fatalf("registered models: got %+v, want selected only", models)
	}

	client.cfg.RegisteredModels = nil
	if err := client.refreshModels(); err != nil {
		t.Fatalf("clear models: %v", err)
	}
	if got := len(client.modelsSnapshot()); got != 0 {
		t.Fatalf("registered models after clearing selection: got %d, want 0", got)
	}
}

func TestRefreshModelsSerializesConcurrentDiscovery(t *testing.T) {
	engine := &concurrentFakeEngine{fakeEngine: fakeEngine{
		name: "openai", models: []*public.Model{{Name: "selected", Engine: "openai"}},
	}}
	client := &Client{
		ctx: context.Background(), cfg: &config.Config{
			RegisteredModels: []string{"selected"}, ModelPrices: map[string]config.ModelPrice{},
		},
		engines: []inference.Engine{engine}, routingRR: map[modelRoute]int{},
	}

	var waitGroup sync.WaitGroup
	for index := 0; index < 4; index++ {
		waitGroup.Add(1)
		go func() {
			defer waitGroup.Done()
			if err := client.refreshModels(); err != nil {
				t.Errorf("refresh models: %v", err)
			}
		}()
	}
	waitGroup.Wait()

	engine.mu.Lock()
	defer engine.mu.Unlock()
	if engine.maxActive != 1 {
		t.Fatalf("concurrent discoveries: got %d, want 1", engine.maxActive)
	}
}

func TestApplyProxyBackendsSkipsUnchangedConfiguration(t *testing.T) {
	backends := []config.ProxyBackend{{
		Name: "primary", BaseURL: "https://example.test/v1", APIKey: "secret", Enabled: true,
	}}
	client := &Client{
		ctx: context.Background(), cfg: &config.Config{ProxyBackends: append([]config.ProxyBackend(nil), backends...)},
	}

	if err := client.applyProxyBackends(backends); err != nil {
		t.Fatalf("apply unchanged backends: %v", err)
	}
	if len(client.engines) != 0 {
		t.Fatalf("unchanged configuration rebuilt engines: %+v", client.engines)
	}
}

func TestClearProxyBackendsWithdrawsInventory(t *testing.T) {
	for _, keepLocal := range []bool{false, true} {
		t.Run(fmt.Sprintf("local=%t", keepLocal), func(t *testing.T) {
			c := &Client{ID: "withdrawal", ctx: t.Context(), cfg: &config.Config{LocalInferenceType: "all", OpenAIKey: "legacy"}}
			gateway := &models.Server{}
			upgrader := websocket.Upgrader{}
			done := make(chan struct{})
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				defer close(done)
				conn, err := upgrader.Upgrade(w, r, nil)
				if err != nil {
					t.Error(err)
					return
				}
				service.HandleClientConnection(models.NewClient(c.ID, "127.0.0.1", conn), gateway)
			}))
			defer server.Close()
			for _, name := range []string{"openai", "responses", "anthropic", "ollama"} {
				if name == "ollama" && !keepLocal {
					continue
				}
				m := &public.Model{Name: name + "-model", Engine: name}
				c.cfg.RegisteredModels = append(c.cfg.RegisteredModels, m.Name)
				c.engines = append(c.engines, &fakeEngine{name: name, models: []*public.Model{m}})
			}
			if err := c.refreshModels(); err != nil {
				t.Fatal(err)
			}
			if err := RegisterClient(c, server.URL, "fixture"); err != nil {
				t.Fatal(err)
			}
			defer func() { _ = c.Close(); <-done }()
			waitRoute := func(name string, want bool) {
				t.Helper()
				deadline := time.Now().Add(2 * time.Second)
				for (gateway.GetClientByModel(name, c.ID) != nil) != want {
					if time.Now().After(deadline) {
						t.Fatalf("gateway route %q: want present=%t", name, want)
					}
					time.Sleep(time.Millisecond)
				}
			}
			for _, name := range c.cfg.RegisteredModels {
				waitRoute(name, true)
			}
			registered := gateway.GetClientByModel("openai-model", c.ID)
			c.handleTCPMessage([]byte(`{"type":"proxy_backends","data":[]}`))
			inventory := c.modelsSnapshot()
			wantCount := 0
			if keepLocal {
				wantCount = 1
			}
			if len(c.engines) != wantCount || len(inventory) != wantCount || keepLocal && inventory[0].Engine != "ollama" || c.cfg.ProxyBackends == nil {
				t.Fatalf("after clear: %d engines, %d advertised models, explicit list = %t", len(c.engines), len(inventory), c.cfg.ProxyBackends != nil)
			}
			for _, name := range c.cfg.RegisteredModels {
				waitRoute(name, keepLocal && name == "ollama-model")
			}
			if got := registered.ModelsSnapshot(); !registered.IsOnline() || got == nil || len(got) != wantCount {
				t.Fatalf("expected live inventory with %d models, got %+v", wantCount, got)
			}
		})
	}
}

func TestDesktopReplayPreservesExplicitProxyCredentials(t *testing.T) {
	for _, tc := range []struct{ flag, env, value string }{
		{"openai-key", "", "fixture"}, {"", "OPENAI_API_KEY", "fixture"},
		{"openai-url", "", "https://explicit.test/v1"}, {"", "OPENAI_API_BASE", "https://explicit.test/v1"},
	} {
		t.Run(tc.flag+tc.env, func(t *testing.T) {
			t.Setenv("OPENAI_API_KEY", "")
			t.Setenv("OPENAI_API_BASE", "")
			oldFlags, oldArgs := flag.CommandLine, os.Args
			t.Cleanup(func() { flag.CommandLine, os.Args = oldFlags, oldArgs })
			flag.CommandLine = flag.NewFlagSet(t.Name(), flag.ContinueOnError)
			path := filepath.Join(t.TempDir(), "config.json")
			fileConfig := `{}`
			if tc.flag == "openai-url" || tc.env == "OPENAI_API_BASE" {
				// Only the URL is explicit. The matching key comes from a legacy file.
				fileConfig = `{"proxy_api_key":"fixture","proxy_backends":[]}`
			}
			if err := os.WriteFile(path, []byte(fileConfig), 0600); err != nil {
				t.Fatal(err)
			}
			os.Args = []string{"starfire", "-engine", "openai", "-config", path}
			if tc.flag != "" {
				os.Args = append(os.Args, "-"+tc.flag, tc.value)
			} else {
				t.Setenv(tc.env, tc.value)
			}
			cfg, err := config.LoadConfig()
			if err != nil {
				t.Fatal(err)
			}
			before := cfg.ConfiguredProxyBackends()
			if len(before) != 1 || before[0].APIKey != "fixture" || (tc.value != "fixture" && before[0].BaseURL != tc.value) {
				t.Fatal("explicit credentials were not selected at startup")
			}
			engine := &fakeEngine{name: "openai"}
			c := &Client{ctx: t.Context(), cfg: cfg, engines: []inference.Engine{engine}}
			for _, replay := range []string{`[]`, `[{"name":"desktop","enabled":false}]`} {
				c.handleTCPMessage([]byte(`{"type":"proxy_backends","data":` + replay + `}`))
				after := cfg.ConfiguredProxyBackends()
				if len(c.engines) != 1 || c.engines[0] != engine || len(after) != 1 || after[0] != before[0] {
					t.Fatal("desktop replay replaced the explicitly configured backend")
				}
			}
		})
	}
}

func TestStandaloneProxyConfigRegistersWithoutOllama(t *testing.T) {
	for _, name := range []string{"STARFIRE_HOST", "STARFIRE_TOKEN", "STARFIRE_ENGINE", "OLLAMA_HOST", "OPENAI_API_KEY", "OPENAI_API_BASE"} {
		t.Setenv(name, "")
	}
	mux := http.NewServeMux()
	for _, name := range []string{"a", "b"} {
		mux.HandleFunc("GET /"+name+"/v1/models", func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "Bearer key-"+name {
				http.Error(w, "wrong backend key", http.StatusUnauthorized)
				return
			}
			fmt.Fprintf(w, `{"data":[{"id":%q},{"id":"unselected"}]}`, name)
		})
	}
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected probe in proxy-only mode: %s %s", r.Method, r.URL.Path)
		http.NotFound(w, r)
	})
	gateway := &models.Server{}
	upgrader := websocket.Upgrader{}
	done := make(chan struct{})
	mux.HandleFunc("GET /register/{id}", func(w http.ResponseWriter, r *http.Request) {
		defer close(done)
		if r.Header.Get("X-Registration-Token") != "node-token" {
			http.Error(w, "wrong registration token", http.StatusUnauthorized)
			return
		}
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		service.HandleClientConnection(models.NewClient(r.PathValue("id"), "127.0.0.1", conn), gateway)
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	path := filepath.Join(t.TempDir(), "config.json")
	fileConfig := fmt.Sprintf(`{
		"host":"%[1]s", "token":"node-token", "model_mode":"proxy", "ollama_host":"%[1]s",
		"proxy_backends":[
			{"name":"a","base_url":"%[1]s/a/v1/","api_key":"key-a","enabled":true},
			{"name":"b","base_url":"%[1]s/b/v1/","api_key":"key-b","enabled":true}
		],
		"registered_models":["a","b"], "model_prices":{"a":{"engine":"openai","oppm":"3.2"}}
	}`, server.URL)
	if err := os.WriteFile(path, []byte(fileConfig), 0600); err != nil {
		t.Fatal(err)
	}
	oldFlags, oldArgs := flag.CommandLine, os.Args
	defer func() { flag.CommandLine, os.Args = oldFlags, oldArgs }()
	flag.CommandLine = flag.NewFlagSet(t.Name(), flag.ContinueOnError)
	os.Args = []string{"starfire", "-config", path, "-port", "0"}
	cfg, err := config.LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if err := config.ValidateConfig(cfg); err != nil {
		t.Fatal(err)
	}
	node, err := NewClient(cfg, NewRuntime(0, 0))
	if err != nil {
		t.Fatal(err)
	}
	if err := RegisterClient(node, cfg.StarFireHost, cfg.JoinToken); err != nil {
		_ = node.Close()
		t.Fatal(err)
	}
	defer func() { _ = node.Close(); <-done }()
	waitForInventory(t, "both standalone proxy models", func() bool {
		return gateway.GetClientByModel("a", node.ID) != nil && gateway.GetClientByModel("b", node.ID) != nil
	})
	if gateway.GetClientByModel("unselected", node.ID) != nil {
		t.Fatal("registered a model outside registered_models")
	}
}
