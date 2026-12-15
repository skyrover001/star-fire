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
