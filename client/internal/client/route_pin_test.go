package client

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"star-fire/client/internal/config"
	"star-fire/pkg/public"
)

func TestApplyProxyBackendsPreservesUnchangedPins(t *testing.T) {
	backend := func(name string) config.ProxyBackend {
		t.Helper()
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet || r.URL.Path != "/v1/models" {
				t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			}
			fmt.Fprint(w, `{"data":[{"id":"shared"}]}`)
		}))
		t.Cleanup(s.Close)
		return config.ProxyBackend{Name: name, Enabled: true, BaseURL: s.URL, APIKey: "fixture", Formats: []string{"openai", "responses"}}
	}
	a, b := backend("primary"), backend("secondary")
	c, err := NewClient(&config.Config{LocalInferenceType: "openai", OpenAIOnly: true, RegisteredModels: []string{"shared"}, ProxyBackends: []config.ProxyBackend{a, b}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	pins := func() []public.ChatRoute {
		t.Helper()
		models := c.modelsSnapshot()
		if len(models) != 1 || len(models[0].Routes) != 2 {
			t.Fatalf("expected two proxy routes, got %+v", models)
		}
		return models[0].Routes
	}
	initial := pins()
	pin := func(r public.ChatRoute) modelRoute {
		return modelRoute{model: "shared", format: "responses", id: r.ID, generation: r.Generation}
	}
	unchanged, err := c.findEngine(pin(initial[1]))
	if err != nil {
		t.Fatal(err)
	}
	a.Formats = []string{"openai", "anthropic"}
	if err := c.applyProxyBackends([]config.ProxyBackend{b, a}); err != nil {
		t.Fatal(err)
	}
	updated := pins()
	if updated[0].ID != initial[1].ID || updated[0].Generation != initial[1].Generation || updated[1].ID != initial[0].ID || updated[1].Generation == initial[0].Generation {
		t.Fatalf("expected only the changed proxy to rotate: before=%+v after=%+v", initial, updated)
	}
	if got, err := c.findEngine(pin(initial[1])); err != nil || got != unchanged {
		t.Fatalf("unchanged proxy lost its alternate engine: %v", err)
	}
	if _, err := c.findEngine(pin(initial[0])); err == nil {
		t.Fatal("obsolete protocol pin remained dispatchable")
	}
	a.APIKey = "replacement"
	if err := c.applyProxyBackends([]config.ProxyBackend{b, a}); err != nil {
		t.Fatal(err)
	}
	rotated := pins()
	if rotated[0].Generation != initial[1].Generation || rotated[1].Generation == updated[1].Generation {
		t.Fatalf("credential change rotated the wrong pins: %+v", rotated)
	}
}

func TestProxyDispatchSelectsSupplyBeforeProtocol(t *testing.T) {
	backend := func(name string) config.ProxyBackend {
		t.Helper()
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet || r.URL.Path != "/v1/models" {
				t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			}
			fmt.Fprint(w, `{"data":[{"id":"shared"}]}`)
		}))
		t.Cleanup(s.Close)
		return config.ProxyBackend{Name: name, Enabled: true, BaseURL: s.URL, APIKey: "fixture", Format: public.FormatOpenAI}
	}
	primary, secondary := backend("primary"), backend("secondary")
	primary.Formats = []string{public.FormatOpenAI, public.FormatResponses}
	c, err := NewClient(&config.Config{
		LocalInferenceType: "openai", OpenAIOnly: true, RegisteredModels: []string{"shared"},
		ProxyBackends: []config.ProxyBackend{primary, secondary},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })

	for _, tc := range []struct {
		format  string
		id      string
		wantErr bool
	}{
		{format: public.FormatOpenAI, id: "primary"},
		{format: public.FormatResponses, id: "secondary", wantErr: true},
		{format: public.FormatOpenAI, id: "primary"},
	} {
		_, route, err := c.selectEngine(modelRoute{model: "shared", format: tc.format})
		if (err != nil) != tc.wantErr || route.ID != tc.id {
			t.Fatalf("format=%s selected route=%+v err=%v, want route=%s err=%t", tc.format, route, err, tc.id, tc.wantErr)
		}
	}
}

func TestProxyModelFormatsAndLivePins(t *testing.T) {
	var reads atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/v1/models" || r.Header.Get("Authorization") != "Bearer fixture" {
			t.Errorf("unexpected discovery: %s %s", r.Method, r.URL.Path)
		}
		reads.Add(1)
		fmt.Fprint(w, `{"data":[{"id":"M"},{"id":"m"}]}`)
	}))
	defer upstream.Close()
	b := config.ProxyBackend{Name: "one", APIKey: "fixture", BaseURL: upstream.URL, Enabled: true, Format: "openai", ModelFormats: map[string][]string{"M": {"responses", "anthropic"}}}
	c, err := NewClient(&config.Config{LocalInferenceType: "openai", OpenAIOnly: true, RegisteredModels: []string{"M", "m"}, ModelPrices: map[string]config.ModelPrice{"M": {Engine: "openai", InputPrice: 3}}, ProxyBackends: []config.ProxyBackend{b}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	pins := func() map[string]public.ChatRoute {
		t.Helper()
		out := make(map[string]public.ChatRoute)
		for _, m := range c.modelsSnapshot() {
			if len(m.Routes) != 1 || m.Routes[0].Formats != m.UpstreamFormats || m.Routes[0].Format != m.UpstreamFormat || m.Engine != "openai" || (m.Name == "M" && m.IPPM != 3) {
				t.Fatalf("lost owner, quote or capabilities: %+v", m)
			}
			out[m.Name] = m.Routes[0]
		}
		return out
	}
	initial := pins()
	if reads.Load() != 1 || initial["M"].Formats != (public.ChatFormats{"responses", "anthropic"}) || initial["m"].Formats != (public.ChatFormats{"openai"}) {
		t.Fatalf("wrong model advertisement: %+v", initial)
	}
	for _, pinned := range []bool{false, true} {
		for _, tc := range []struct{ model, format, want string }{{"M", "anthropic", "anthropic"}, {"M", "responses", "responses"}, {"M", "openai", ""}, {"m", "responses", ""}, {"m", "openai", "openai"}} {
			route := modelRoute{model: tc.model, format: tc.format}
			if pinned {
				route.id, route.generation = initial[tc.model].ID, initial[tc.model].Generation
			}
			engine, err := c.findEngine(route)
			if (err == nil) != (tc.want != "") || err == nil && engine.Format() != tc.want {
				t.Errorf("route %+v, wanted %q: %v", route, tc.want, err)
			}
		}
	}
	b.ModelFormats = map[string][]string{"M": {"anthropic"}}
	if err := c.applyProxyBackends([]config.ProxyBackend{b}); err != nil {
		t.Fatal(err)
	}
	next := pins()
	if next["M"].Format != "anthropic" || next["M"].Generation == initial["M"].Generation || next["m"] != initial["m"] {
		t.Fatalf("wrong pins after update: %+v", next)
	}
	if _, err := c.findEngine(modelRoute{model: "M", format: "anthropic", id: initial["M"].ID, generation: initial["M"].Generation}); err == nil {
		t.Fatal("old model pin survived update")
	}
	b.ModelFormats["M"] = []string{" Anthropic ", "anthropic"}
	if err := c.applyProxyBackends([]config.ProxyBackend{b}); err != nil || reads.Load() != 2 || pins()["M"] != next["M"] {
		t.Fatalf("equivalent update triggered rediscovery: %v", err)
	}
}

func TestFailoverNodePinnedDispatch(t *testing.T) {
	var calls atomic.Int32
	oldStarted, release := make(chan struct{}), make(chan struct{})
	resume := sync.OnceFunc(func() { close(release) })
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/models", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, `{"data":[{"id":"shared"}]}`) })
	mux.HandleFunc("POST /v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var req struct{ User string }
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			return
		}
		wait := map[string]string{"Bearer private-key-a": "2", "Bearer private-key-b": "3", "Bearer replacement-key": "4"}[r.Header.Get("Authorization")]
		if req.User == "held" {
			close(oldStarted)
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
			wait = "71"
		}
		w.Header().Set("Retry-After", wait)
		w.WriteHeader(429)
		fmt.Fprint(w, `{"error":{"code":"rate_limit_exceeded","message":"private request text"}}`)
	})
	upstream := httptest.NewServer(mux)
	defer upstream.Close()
	defer resume()
	type response struct {
		fp     string
		frames []public.WSMessage
	}
	received := make(chan response, 4)
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var upgrader websocket.Upgrader
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		result := response{fp: strings.TrimPrefix(r.URL.Path, "/response/")}
		for {
			var frame public.WSMessage
			if err := conn.ReadJSON(&frame); err != nil {
				break
			}
			result.frames = append(result.frames, frame)
		}
		received <- result
	}))
	defer gateway.Close()
	c := &Client{ctx: t.Context(), cfg: &config.Config{DesktopInventory: true}, starFireHost: gateway.URL, routingRR: make(map[modelRoute]int)}
	update := registrationInventory{Engine: "openai", OllamaCapacity: new(int), MaxConnections: new(int),
		Models: []ModelPriceMessage{{Engine: "openai", Model: "shared", InputPrice: 1, OutputPrice: 2, CachedInputPrice: 0.25}},
		ProxyBackends: []config.ProxyBackend{
			{Name: "desk", RouteID: "primary", Enabled: true, BaseURL: upstream.URL, Format: "openai", APIKey: "private-key-a"},
			{Name: "secondary", Enabled: true, BaseURL: upstream.URL, Format: "openai", APIKey: "private-key-b"},
		},
	}
	apply := func() {
		t.Helper()
		if err := c.applyRegistrationInventory(update); err != nil {
			t.Fatal(err)
		}
	}
	apply()
	initial := c.modelsSnapshot()
	if len(initial) != 1 || len(initial[0].Routes) != 2 || initial[0].IPPM != 1 || initial[0].OPPM != 2 || initial[0].CIPPM != 0.25 {
		t.Fatalf("initial inventory: %+v", initial)
	}
	a, b := initial[0].Routes[0], initial[0].Routes[1]
	if a.ID != "primary" || b.ID != "secondary" || a.Generation == "" || b.Generation == "" || a.Generation == b.Generation || a.Format != "openai" || b.Format != "openai" {
		t.Fatalf("routes: %+v", initial[0].Routes)
	}
	unchanged, err := c.discoverModels(t.Context())
	if err != nil || unchanged || !slices.Equal(initial[0].Routes, c.modelsSnapshot()[0].Routes) {
		t.Fatalf("ordinary discovery changed pins: %v", err)
	}
	dispatch := func(fp, model string, pin public.ChatRoute) {
		c.handleChatMessage(public.WSMessage{FingerPrint: fp, Format: pin.Format, TargetRouteID: pin.ID, TargetGeneration: pin.Generation, Content: map[string]any{"model": model, "user": fp, "stream": fp == "held"}})
	}
	expect := func(fp string, requested, actual public.ChatRoute, wait string) {
		t.Helper()
		var got response
		select {
		case got = <-received:
		case <-time.After(5 * time.Second):
			t.Fatalf("no response for %s", fp)
		}
		if got.fp != fp || len(got.frames) != 1 || got.frames[0].Type != public.MODEL_ERROR || got.frames[0].FingerPrint != fp {
			t.Fatalf("response for %s: %+v", fp, got)
		}
		want := public.UpstreamErrorInfo{Version: 1, Origin: public.OriginNode, Code: "route_unavailable", RouteID: requested.ID, RouteGeneration: requested.Generation}
		if wait != "" {
			want = public.UpstreamErrorInfo{Version: 1, Origin: public.OriginUpstreamHTTP, HTTPStatus: 429, Code: "rate_limit_exceeded", RetryAfter: wait, RouteID: actual.ID, RouteGeneration: actual.Generation}
		}
		if info := got.frames[0].ErrorInfo; info == nil || *info != want {
			t.Fatalf("%s: evidence %+v, want %+v", fp, info, want)
		}
	}
	reject := func(fp, model string, pin public.ChatRoute) {
		t.Helper()
		count := calls.Load()
		dispatch(fp, model, pin)
		expect(fp, pin, public.ChatRoute{}, "")
		if calls.Load() != count {
			t.Fatalf("rejected pin %s contacted upstream", fp)
		}
	}
	for _, invalid := range []public.ChatRoute{{ID: a.ID}, {Generation: a.Generation}, {ID: a.ID, Generation: b.Generation}, {ID: a.ID, Generation: a.Generation, Format: "responses"}} {
		reject("wrong-pin", "shared", invalid)
	}
	reject("wrong-model", "other", a)
	dispatch("pinned-b", "shared", b)
	expect("pinned-b", b, b, "3")
	dispatch("rr1", "shared", public.ChatRoute{})
	expect("rr1", public.ChatRoute{}, a, "2")
	dispatch("rr2", "shared", public.ChatRoute{})
	expect("rr2", public.ChatRoute{}, b, "3")

	// One SDK stream keeps its old route identity while a new generation of
	// the same engine serves a non-streaming request with different headers.
	dispatch("held", "shared", a)
	select {
	case <-oldStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("old attempt did not start")
	}
	c.handleModelPriceUpdate(public.WSMessage{Content: public.ModelPriceUpdate{Model: "shared", IPPM: 1, OPPM: 2, CIPPM: 0.5}})
	updated := c.modelsSnapshot()[0]
	a2, b2 := updated.Routes[0], updated.Routes[1]
	if updated.CIPPM != 0.5 || a2.Generation == a.Generation || b2.Generation == b.Generation || initial[0].Routes[0] != a || initial[0].CIPPM != 0.25 {
		t.Fatal("price update did not isolate old and new inventory")
	}
	reject("old-price", "shared", a)
	dispatch("new-price", "shared", a2)
	expect("new-price", a2, a2, "2")
	resume()
	expect("held", a, a, "71")
	c.SetModelPrice("openai", 1, 2, 0.75, "shared")
	a3, b3 := c.modelsSnapshot()[0].Routes[0], c.modelsSnapshot()[0].Routes[1]
	if a2.Generation == a3.Generation || b2.Generation == b3.Generation {
		t.Fatal("desktop quote change retained stale pins")
	}
	c.SetModelPrice("openai", 1, 2, 0.75, "shared")
	if c.modelsSnapshot()[0].Routes[0] != a3 {
		t.Fatal("same quote rotated the generation")
	}
	update.Models[0].CachedInputPrice = 0.75
	update.ProxyBackends[0].APIKey = "replacement-key"
	apply()
	replacement := c.modelsSnapshot()[0].Routes
	if replacement[0].ID != a.ID || replacement[0].Generation == a3.Generation || replacement[1] != b3 {
		t.Fatalf("key replacement: %+v", replacement)
	}
	reject("old-key", "shared", a3)
	dispatch("new-key", "shared", replacement[0])
	expect("new-key", replacement[0], replacement[0], "4")
	if _, err := c.findEngine(modelRoute{model: "shared", format: public.FormatResponses}); err == nil {
		t.Fatal("unpinned dispatch fell back to an incompatible protocol")
	}
	update.ProxyBackends[0].Formats = []string{public.FormatOpenAI, public.FormatResponses}
	apply()
	multi := c.modelsSnapshot()[0].Routes
	if len(multi) != 2 || multi[0].Generation == replacement[0].Generation || multi[1] != replacement[1] {
		t.Fatalf("format change should rotate only the changed route: %+v", multi)
	}
	reject("old-protocols", "shared", replacement[0])
	engine, actual, err := c.selectEngine(modelRoute{model: "shared", format: public.FormatResponses, id: multi[0].ID, generation: multi[0].Generation})
	if err != nil || actual != multi[0] || engine.Format() != public.FormatResponses {
		t.Fatalf("alternate protocol on updated pin: %+v, %v", actual, err)
	}
	if changed, err := c.discoverModels(t.Context()); err != nil || changed || !slices.Equal(multi, c.modelsSnapshot()[0].Routes) {
		t.Fatalf("rediscovery rotated a multi-format pin: %v", err)
	}
	update.ProxyBackends[0].BaseURL = upstream.URL + "/v1/"
	update.ProxyBackends[1].RouteID = b.ID
	apply()
	if got := c.modelsSnapshot()[0].Routes; !slices.Equal(multi, got) {
		t.Fatalf("equivalent desktop URL or public alias rotated pins: before=%+v after=%+v", multi, got)
	}
	update.ProxyBackends[0].ModelFormats = map[string][]string{"shared": {"anthropic"}}
	apply()
	overridden := c.modelsSnapshot()[0]
	if len(overridden.Routes) != 2 || overridden.Routes[0].Generation == multi[0].Generation || overridden.Routes[1] != multi[1] || overridden.Engine != "openai" || overridden.CIPPM != 0.75 {
		t.Fatalf("desktop model override changed owner, price or unrelated pin: %+v", overridden)
	}
	reject("old-model-formats", "shared", multi[0])
	pin := overridden.Routes[0]
	engine, _, err = c.selectEngine(modelRoute{model: "shared", format: "anthropic", id: pin.ID, generation: pin.Generation})
	if err != nil || engine.Format() != "anthropic" || pin.Formats != (public.ChatFormats{"anthropic"}) {
		t.Fatalf("desktop model override failed to replace backend defaults: %+v, %v", pin, err)
	}
	update.ProxyBackends[1].RouteID = a.ID
	apply()
	if routes := c.modelsSnapshot()[0].Routes; len(routes) != 0 {
		t.Fatalf("ambiguous aliases advertised: %+v", routes)
	}
	reject("ambiguous", "shared", replacement[0])
	if count := calls.Load(); count != 6 {
		t.Errorf("inference POSTs=%d, want 6", count)
	}
}
