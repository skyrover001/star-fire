package models

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	configs "star-fire/config"
	"star-fire/pkg/public"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
)

func newTestDirectBackendDB(t *testing.T) *DirectBackendDB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("open test database: %v", err)
	}
	return NewDirectBackendDB(db)
}

func testBackend(id string, prio int, maxConns int, models ...string) *DirectBackend {
	ms := make([]*public.Model, 0, len(models))
	for _, name := range models {
		ms = append(ms, &public.Model{Name: name, IPPM: 2.0, OPPM: 6.0, CIPPM: 0.5})
	}
	return &DirectBackend{
		ID:       id,
		Name:     "backend-" + id,
		BaseURL:  "http://" + id + ":8000/v1",
		Format:   "openai",
		Enabled:  true,
		MaxConns: maxConns,
		Priority: prio,
		Models:   ms,
	}
}

// registryBackend 从 server 注册表中取回指定 id 的后端（LoadDirectBackends 会从 DB 重建指针，
// 测试对本地对象做的修改不会反映到注册表，必须取注册表里的真实对象）。
func registryBackend(t *testing.T, server *Server, id string) *DirectBackend {
	t.Helper()
	server.directBackendsMu.RLock()
	defer server.directBackendsMu.RUnlock()
	for _, list := range server.directBackends {
		for _, b := range list {
			if b.ID == id {
				return b
			}
		}
	}
	t.Fatalf("backend %s not in registry", id)
	return nil
}

func TestUnifiedAffinityDirectRefresh(t *testing.T) {
	s := &Server{DirectBackendDB: newTestDirectBackendDB(t)}
	cfg := testBackend("A", 1, 4, "m")
	reload := func() *DirectBackend {
		t.Helper()
		if err := s.DirectBackendDB.Save(cfg); err != nil {
			t.Fatal(err)
		}
		if err := s.LoadDirectBackends(); err != nil {
			t.Fatal(err)
		}
		return registryBackend(t, s, cfg.ID)
	}
	inflight := reload()
	inflight.UpdateCacheHit(1)
	cfg.Models[0].IPPM++
	live := reload()
	inflight.UpdateCacheHit(0)
	if live.affinityGeneration != inflight.affinityGeneration || live.GetCacheHitEMA() != 0.8 {
		t.Errorf("price refresh lost an in-flight sample: %v", live.GetCacheHitEMA())
	}
	for _, change := range []func(){func() { cfg.APIKey = "rotated" }, func() { cfg.BaseURL += "/new" }} {
		change()
		next := reload()
		live.UpdateCacheHit(1)
		if live.affinityGeneration == next.affinityGeneration || next.GetCacheHitEMA() != 0 {
			t.Fatal("replacement inherited stale affinity or cache samples")
		}
		live = next
	}
}

func TestDirectMarketplaceViews(t *testing.T) {
	server := &Server{DirectBackendDB: newTestDirectBackendDB(t)}
	backend := testBackend("view", 3, 0, "direct-only")
	backend.APIKey = "secret-api-key"
	if err := server.DirectBackendDB.Save(backend); err != nil {
		t.Fatal(err)
	}
	if err := server.LoadDirectBackends(); err != nil {
		t.Fatal(err)
	}
	loaded := registryBackend(t, server, "view")
	loaded.ObserveRequestLatency(12, true)
	loaded.ObserveRequestLatency(40, false)
	loaded.UpdateReliability(1)
	if err := server.LoadDirectBackends(); err != nil {
		t.Fatal(err)
	}
	views := server.DirectBackendViews("direct-only")
	if len(views) != 1 || views[0].MaxConns != 1 || views[0].TTFTMs != 12 || views[0].ResponseLatencyMs != 40 || views[0].ReliabilityEMA <= 0.5 {
		t.Fatalf("incorrect view after reload: %+v", views)
	}
	body, err := json.Marshal(views)
	if err != nil || strings.Contains(string(body), "secret-api-key") || strings.Contains(string(body), "base_url") || strings.Contains(string(body), "api_key") {
		t.Fatalf("unsafe view: %s, %v", body, err)
	}
	market := server.GetAllModels()
	if len(market) != 1 || market[0].Direct == nil || market[0].Direct.Count != 1 || market[0].Direct.Healthy != 1 || market[0].Direct.Input != [2]float64{2, 2} {
		t.Fatalf("incorrect direct-only marketplace: %+v", market)
	}
	if len(server.DirectBackendViews("unknown")) != 0 {
		t.Fatal("unknown model must have empty direct supply")
	}
}

func TestDirectBackendFormatsRoundTrip(t *testing.T) {
	ddb := newTestDirectBackendDB(t)
	b := testBackend("multi", 1, 4, "model")
	b.Formats = []string{public.FormatAnthropic, public.FormatOpenAI, public.FormatAnthropic}
	if err := ddb.Save(b); err != nil {
		t.Fatal(err)
	}
	list, err := ddb.List()
	if err != nil || len(list) != 1 {
		t.Fatalf("list = %v, %v", list, err)
	}
	if list[0].Format != public.FormatAnthropic || !reflect.DeepEqual(list[0].Formats, []string{public.FormatAnthropic, public.FormatOpenAI}) {
		t.Fatalf("formats = %q %v", list[0].Format, list[0].Formats)
	}
	if !list[0].ChatFormats().Supports(public.FormatOpenAI) || list[0].ChatFormats().Supports(public.FormatResponses) {
		t.Fatalf("unexpected chat formats: %v", list[0].ChatFormats())
	}
}

func TestDirectModelFormats(t *testing.T) {
	s := &Server{DirectBackendDB: newTestDirectBackendDB(t)}
	cfg := testBackend("one", 1, 1, "M", "m")
	cfg.Formats = []string{"anthropic"}
	cfg.Models[0].UpstreamFormats = public.ChatFormats{"openai-responses", "openai"}
	reload := func() *DirectBackend {
		t.Helper()
		if err := s.DirectBackendDB.Save(cfg); err != nil {
			t.Fatal(err)
		}
		if err := s.LoadDirectBackends(); err != nil {
			t.Fatal(err)
		}
		return registryBackend(t, s, cfg.ID)
	}
	b := reload()
	override, ok := b.ChatCandidate("M")
	inherited, found := b.ChatCandidate("m")
	if !ok || !found || override.Formats != (public.ChatFormats{"responses", "openai"}) || inherited.Formats != (public.ChatFormats{"anthropic"}) {
		t.Fatalf("wrong model offers: %v, %v", override.Formats, inherited.Formats)
	}
	views := s.DirectBackendViews("M")
	if len(views) != 1 || views[0].Formats != override.Formats || views[0].Format != "responses" {
		t.Fatalf("marketplace: %+v", views)
	}
	selection := ChatSelection{Model: "M", Direct: true, Cap: override.Quote}
	wrong := override
	wrong.Format = "anthropic"
	if s.ReserveChat(selection, wrong) || !s.ReserveChat(selection, override) {
		t.Fatal("reservation ignored model protocols")
	}
	selection.Model = "m"
	if s.ReserveChat(selection, inherited) {
		t.Fatal("per-model protocols created extra capacity")
	}
	b.DecrActive()
	if !s.ReserveChat(selection, inherited) {
		t.Fatal("shared capacity not released")
	}
	b.DecrActive()
	cfg = b
	cfg.Formats = []string{"openai"}
	next := reload()
	after, _ := next.ChatCandidate("m")
	stable, _ := next.ChatCandidate("M")
	if after.Format != "openai" || stable.Formats != override.Formats || s.ReserveChat(selection, inherited) {
		t.Fatal("invalid inheritance or stale reservation after reload")
	}
	cfg.Models[0].UpstreamFormats = public.ChatFormats{"unknown"}
	if err := s.DirectBackendDB.Save(cfg); err == nil {
		t.Fatal("saved unsupported model protocol")
	}
}

func TestDirectBackendModelsRoundTrip(t *testing.T) {
	ddb := newTestDirectBackendDB(t)
	b := testBackend("b1", 10, 4, "qwen3-32b", "qwen3-8b")
	if err := ddb.Save(b); err != nil {
		t.Fatalf("save: %v", err)
	}
	list, err := ddb.List()
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(list) != 1 {
		t.Fatalf("list len = %d, want 1", len(list))
	}
	got := list[0]
	if len(got.Models) != 2 {
		t.Fatalf("models len = %d, want 2 (AfterFind restore failed)", len(got.Models))
	}
	if got.Models[0].Name != "qwen3-32b" || got.Models[0].IPPM != 2.0 {
		t.Fatalf("model[0] = %+v, want qwen3-32b/2.0", got.Models[0])
	}
}

func TestDirectBackendPriceFor(t *testing.T) {
	b := testBackend("b1", 10, 4, "qwen3-32b")
	ippm, oppm, cippm, ok := b.PriceFor("qwen3-32b")
	if !ok || ippm != 2.0 || oppm != 6.0 || cippm != 0.5 {
		t.Fatalf("PriceFor known = %v/%v/%v/%v, want 2/6/0.5/true", ippm, oppm, cippm, ok)
	}
	if _, _, _, ok := b.PriceFor("nope"); ok {
		t.Fatalf("PriceFor unknown should be !ok")
	}
}

func TestDirectCooldownAlwaysOn(t *testing.T) {
	// 即使 LB_COOLDOWN_ENABLED=false，Direct 冷却仍生效
	old := configs.Config.LBCooldownEnabled
	configs.Config.LBCooldownEnabled = false
	defer func() { configs.Config.LBCooldownEnabled = old }()

	b := testBackend("b1", 10, 4, "qwen3-32b")
	if b.InCooldown() {
		t.Fatalf("fresh backend should not be in cooldown")
	}
	b.IncrFailures()
	if !b.InCooldown() {
		t.Fatalf("IncrFailures should trip cooldown even when LB_COOLDOWN_ENABLED=false")
	}
	b.ResetFailures()
	if b.InCooldown() {
		t.Fatalf("ResetFailures should clear cooldown")
	}
}

func TestDirectBackendLatencyEMA(t *testing.T) {
	b := testBackend("b1", 10, 4, "qwen3-32b")
	b.SetLatencyEMA(100)
	if got := b.GetLatencyEMA(); got != 100 {
		t.Fatalf("first EMA = %v, want 100", got)
	}
	b.SetLatencyEMA(200)
	// alpha 默认 0.3：0.3*200 + 0.7*100 = 130
	if got := b.GetLatencyEMA(); got < 129 || got > 131 {
		t.Fatalf("second EMA = %v, want ~130", got)
	}
}

func TestDirectLatencySelectionAndReservation(t *testing.T) {
	old := configs.Config.DirectBackendsEnabled
	configs.Config.DirectBackendsEnabled = true
	t.Cleanup(func() { configs.Config.DirectBackendsEnabled = old })
	s := newM2Server(t)
	b := testBackend("A", 1, 1, "M")
	b.SetHealthy(true)
	s.directBackends["M"] = []*DirectBackend{b}
	p := ChatSelection{Model: "M", Direct: true, Cap: ChatPrice{2, 6, .5}}
	check := func(stream bool, limit int, want bool) {
		t.Helper()
		p.Stream, p.MaxLatency = stream, limit
		if candidates := s.ChatCandidates(p); (len(candidates) == 1) != want {
			t.Errorf("candidates stream=%t limit=%d: got %d, want eligible=%t", stream, limit, len(candidates), want)
		}
		for _, routing := range []string{"stability", "cost"} {
			p.Routing = routing
			if _, got := s.PickLegacyChat(p, nil, nil); (got == b) != want {
				t.Errorf("%s stream=%t limit=%d: want eligible=%t", routing, stream, limit, want)
			}
		}
	}
	check(true, 1, true)
	b.SetLatencyEMA(80)
	check(false, 79, false)
	check(true, 80, true)
	b.ObserveRequestLatency(40, true)
	check(false, 50, false)
	b.ObserveRequestLatency(200, false)
	check(false, 0, true)
	check(false, 199, false)
	check(false, 200, true)
	check(true, 41, true)
	for _, stream := range []bool{true, false} {
		p.Stream, p.MaxLatency = stream, 200
		cs := s.ChatCandidates(p)
		if len(cs) != 1 {
			t.Fatalf("expected eligible candidate before latency change, got %d", len(cs))
		}
		b.ObserveRequestLatency(2000, stream)
		if s.ReserveChat(p, cs[0]) || s.ReserveDirectWithTolerance(b, p.Model, p.MaxLatency, stream) || b.GetActive() != 0 {
			t.Fatalf("stale latency reservation consumed capacity: stream=%t active=%d", stream, b.GetActive())
		}
	}
}

func TestDirectConcurrentReservations(t *testing.T) {
	old := configs.Config.DirectBackendsEnabled
	configs.Config.DirectBackendsEnabled = true
	t.Cleanup(func() { configs.Config.DirectBackendsEnabled = old })
	s := newM2Server(t)
	b := testBackend("A", 1, 1, "M")
	b.Formats = []string{"openai", "anthropic", "responses"}
	b.SetHealthy(true)
	s.directBackends["M"] = []*DirectBackend{b}
	p := ChatSelection{Model: "M", Direct: true, Cap: ChatPrice{2, 6, .5}}
	cs := s.ChatCandidates(p)
	if len(cs) != 1 {
		t.Fatalf("one backend advertised as %d candidates", len(cs))
	}
	const contenders = 64
	start, result := make(chan struct{}), make(chan bool, contenders)
	for i := range contenders {
		go func() {
			<-start
			if i%2 == 0 {
				result <- s.ReserveDirectWithTolerance(b, p.Model, 0, false)
				return
			}
			c := cs[0]
			c.Format = b.Formats[i%len(b.Formats)]
			result <- s.ReserveChat(p, c)
		}()
	}
	close(start)
	reserved := 0
	for range contenders {
		if <-result {
			reserved++
		}
	}
	if reserved != 1 || b.GetActive() != 1 {
		t.Fatalf("reserved=%d active=%d, want one shared slot", reserved, b.GetActive())
	}
	b.DecrActive()
	if b.GetActive() != 0 || !s.ReserveChat(p, cs[0]) {
		t.Fatal("released slot was not reusable")
	}
	b.DecrActive()
}

func TestPickDirectFilters(t *testing.T) {
	ddb := newTestDirectBackendDB(t)
	server := &Server{DirectBackendDB: ddb}

	// disabled 后端载入时被排除
	disabled := testBackend("disabled", 1, 4, "qwen3-32b")
	disabled.Enabled = false
	if err := ddb.Save(disabled); err != nil {
		t.Fatalf("save disabled: %v", err)
	}
	// 正常后端
	healthy := testBackend("healthy", 10, 4, "qwen3-32b")
	if err := ddb.Save(healthy); err != nil {
		t.Fatalf("save healthy: %v", err)
	}
	if err := server.LoadDirectBackends(); err != nil {
		t.Fatalf("load: %v", err)
	}
	// 只有 healthy 被载入
	if got := server.PickDirect("qwen3-32b", "", nil); got == nil || got.ID != "healthy" {
		t.Fatalf("PickDirect = %+v, want healthy", got)
	}

	// unhealthy 被过滤
	regHealthy := registryBackend(t, server, "healthy")
	regHealthy.SetHealthy(false)
	if got := server.PickDirect("qwen3-32b", "", nil); got != nil {
		t.Fatalf("PickDirect should filter unhealthy, got %+v", got)
	}
	regHealthy.SetHealthy(true)

	// 冷却被过滤
	regHealthy.IncrFailures()
	if got := server.PickDirect("qwen3-32b", "", nil); got != nil {
		t.Fatalf("PickDirect should filter cooldown, got %+v", got)
	}
	regHealthy.ResetFailures()

	// 饱和（Active==MaxConns）被过滤
	regHealthy.MaxConns = 2
	regHealthy.IncrActive()
	regHealthy.IncrActive()
	if got := server.PickDirect("qwen3-32b", "", nil); got != nil {
		t.Fatalf("PickDirect should filter saturated, got %+v", got)
	}
	regHealthy.DecrActive()
	regHealthy.DecrActive()

	// 无该模型价格被过滤
	if got := server.PickDirect("no-such-model", "", nil); got != nil {
		t.Fatalf("PickDirect should filter no-price model, got %+v", got)
	}
}

func TestPickDirectPriceCap(t *testing.T) {
	ddb := newTestDirectBackendDB(t)
	server := &Server{DirectBackendDB: ddb}
	b := testBackend("b1", 10, 4, "qwen3-32b") // IPPM=2, OPPM=6
	if err := ddb.Save(b); err != nil {
		t.Fatalf("save: %v", err)
	}
	if err := server.LoadDirectBackends(); err != nil {
		t.Fatalf("load: %v", err)
	}

	// 无价格帽 → 命中
	if got := server.PickDirect("qwen3-32b", "", nil); got == nil {
		t.Fatalf("PickDirect without cap should hit")
	}

	// 价格帽低于后端价格 → 过滤
	server.UserPriceCapDB = NewUserPriceCapDB(ddb.db)
	server.UserPriceCapDB.setCache("u1:qwen3-32b", 1.0, 100.0, 100.0)
	if got := server.PickDirect("qwen3-32b", "u1", nil); got != nil {
		t.Fatalf("PickDirect should filter over-price-cap, got %+v", got)
	}
	// 价格帽足够 → 命中
	server.UserPriceCapDB.setCache("u1:qwen3-32b", 100.0, 100.0, 100.0)
	if got := server.PickDirect("qwen3-32b", "u1", nil); got == nil {
		t.Fatalf("PickDirect with sufficient cap should hit")
	}
}

func TestPickDirectPriorityThenLoad(t *testing.T) {
	ddb := newTestDirectBackendDB(t)
	server := &Server{DirectBackendDB: ddb}

	// 两层 Priority：低值层优先
	lowPrio := testBackend("low", 1, 4, "qwen3-32b")
	highPrio := testBackend("high", 10, 4, "qwen3-32b")
	if err := ddb.Save(lowPrio); err != nil {
		t.Fatalf("save low: %v", err)
	}
	if err := ddb.Save(highPrio); err != nil {
		t.Fatalf("save high: %v", err)
	}
	if err := server.LoadDirectBackends(); err != nil {
		t.Fatalf("load: %v", err)
	}
	if got := server.PickDirect("qwen3-32b", "", nil); got == nil || got.ID != "low" {
		t.Fatalf("PickDirect = %+v, want low (lower priority)", got)
	}

	// 同层选 Active/MaxConns 低者
	lowPrio2 := testBackend("low2", 1, 4, "qwen3-32b")
	if err := ddb.Save(lowPrio2); err != nil {
		t.Fatalf("save low2: %v", err)
	}
	if err := server.LoadDirectBackends(); err != nil {
		t.Fatalf("load: %v", err)
	}
	// 让 low 更忙（Active=3/4=0.75），low2 空闲（0/4=0）
	regLow := registryBackend(t, server, "low")
	regLow.IncrActive()
	regLow.IncrActive()
	regLow.IncrActive()
	if got := server.PickDirect("qwen3-32b", "", nil); got == nil || got.ID != "low2" {
		t.Fatalf("PickDirect = %+v, want low2 (lower load in same priority)", got)
	}
}

func TestPickDirectExclude(t *testing.T) {
	ddb := newTestDirectBackendDB(t)
	server := &Server{DirectBackendDB: ddb}
	b := testBackend("b1", 10, 4, "qwen3-32b")
	if err := ddb.Save(b); err != nil {
		t.Fatalf("save: %v", err)
	}
	if err := server.LoadDirectBackends(); err != nil {
		t.Fatalf("load: %v", err)
	}
	exclude := map[string]bool{"direct:b1": true}
	if got := server.PickDirect("qwen3-32b", "", exclude); got != nil {
		t.Fatalf("PickDirect should respect exclude, got %+v", got)
	}
}

func TestPickDirectNoSupply(t *testing.T) {
	ddb := newTestDirectBackendDB(t)
	server := &Server{DirectBackendDB: ddb}
	if err := server.LoadDirectBackends(); err != nil {
		t.Fatalf("load: %v", err)
	}
	if got := server.PickDirect("qwen3-32b", "", nil); got != nil {
		t.Fatalf("PickDirect with no supply should return nil, got %+v", got)
	}
}

func TestDirectBackendDBSetEnabledDelete(t *testing.T) {
	ddb := newTestDirectBackendDB(t)
	b := testBackend("b1", 10, 4, "qwen3-32b")
	if err := ddb.Save(b); err != nil {
		t.Fatalf("save: %v", err)
	}
	if err := ddb.SetEnabled("b1", false); err != nil {
		t.Fatalf("set enabled: %v", err)
	}
	list, _ := ddb.List()
	if len(list) != 1 || list[0].Enabled {
		t.Fatalf("after disable: %+v", list)
	}
	if err := ddb.Delete("b1"); err != nil {
		t.Fatalf("delete: %v", err)
	}
	list, _ = ddb.List()
	if len(list) != 0 {
		t.Fatalf("after delete len = %d, want 0", len(list))
	}
}

// TestDirectReliabilityEMA 成功采样提高、失败采样降低、未初始化为中性值。
func TestDirectReliabilityEMA(t *testing.T) {
	b := &DirectBackend{}

	// 未初始化 → 中性值 0.5
	if got := b.GetReliabilityEMA(); got != 0.5 {
		t.Fatalf("uninitialized reliability = %v, want 0.5", got)
	}

	// 连续成功 → 提高
	b.UpdateReliability(1)
	b.UpdateReliability(1)
	b.UpdateReliability(1)
	if got := b.GetReliabilityEMA(); got <= 0.5 {
		t.Fatalf("after successes reliability = %v, want > 0.5", got)
	}

	// 连续失败 → 降低
	b.UpdateReliability(0)
	b.UpdateReliability(0)
	b.UpdateReliability(0)
	if got := b.GetReliabilityEMA(); got >= 0.5 {
		t.Fatalf("after failures reliability = %v, want < 0.5", got)
	}

	// 越界采样被钳制
	b.UpdateReliability(5)
	if got := b.GetReliabilityEMA(); got > 1 {
		t.Fatalf("reliability out of range = %v", got)
	}
	b.UpdateReliability(-1)
	if got := b.GetReliabilityEMA(); got < 0 {
		t.Fatalf("reliability out of range = %v", got)
	}
}
