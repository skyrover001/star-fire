package models

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"gorm.io/gorm"
	configs "star-fire/config"
)

func chatHealthServer(t *testing.T) (*Server, ChatCandidate) {
	t.Helper()
	db := openChatTestDB(t)
	if err := db.AutoMigrate(&ChatIsolation{}); err != nil {
		t.Fatal(err)
	}
	return &Server{DB: db}, ChatCandidate{Key: "direct:A", BackendID: "direct:A", Binding: configs.ChatSupplyBinding{Domain: "operator", Provider: "coding_plan", Quota: "shared"}}
}

func TestFailoverSharedProbeLease(t *testing.T) {
	a, ca := chatHealthServer(t)
	db, err := gorm.Open(a.DB.Dialector, &gorm.Config{Logger: a.DB.Logger})
	if err != nil {
		t.Fatal(err)
	}
	pool, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pool.Close() })
	b, cb := &Server{DB: db}, ca
	cb.Key, cb.BackendID = "direct:B", "direct:B"
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Millisecond)
	scope, _ := ca.Scope("quota", "M")
	if err := a.CoolChat(ctx, scope, "quota_exhausted", now, now, true); err != nil {
		t.Fatal(err)
	}
	type claim struct {
		ok    bool
		probe ChatProbe
		err   error
	}
	start := make(chan struct{})
	results := make(chan claim, 2)
	for server, candidate := range map[*Server]ChatCandidate{a: ca, b: cb} {
		go func() {
			<-start
			ok, probe, err := server.AdmitChat(ctx, candidate, "M", now, true, time.Minute)
			results <- claim{ok, probe, err}
		}()
	}
	close(start)
	first, second := <-results, <-results
	if first.err != nil || second.err != nil || first.ok == second.ok {
		t.Fatalf("expected one lease: %+v / %+v", first, second)
	}
	old := first.probe
	if second.ok {
		old = second.probe
	}
	// An expired lease can be reclaimed without changing the isolation revision.
	now = now.Add(3 * time.Minute)
	ok, live, err := b.AdmitChat(ctx, cb, "M", now, true, time.Minute)
	if err != nil || !ok || live.id == "" || live.id == old.id {
		t.Fatalf("takeover: %+v, %v", live, err)
	}
	checkStale := func(p ChatProbe, want ChatIsolation) {
		t.Helper()
		for _, outcome := range []ChatProbeOutcome{ChatProbeSucceeded, ChatProbeFailed, ChatProbeReleased} {
			if err := a.FinishChatProbe(ctx, p, outcome, now); err != nil {
				t.Fatal(err)
			}
			var got ChatIsolation
			if err := b.DB.Take(&got, "scope = ?", scope).Error; err != nil || got != want {
				t.Fatalf("late outcome %v changed isolation: %+v, want %+v (%v)", outcome, got, want, err)
			}
		}
	}
	var leased ChatIsolation
	if err := b.DB.Take(&leased, "scope = ?", scope).Error; err != nil || leased.Probe != live.id {
		t.Fatalf("current lease: %+v, %v", leased, err)
	}
	checkStale(old, leased)
	// Independent evidence supersedes even the currently running probe.
	reset := now.Add(time.Hour)
	if err := a.CoolChat(ctx, scope, "quota_exhausted", now, reset, true); err != nil {
		t.Fatal(err)
	}
	var renewed ChatIsolation
	if err := a.DB.Take(&renewed, "scope = ?", scope).Error; err != nil || renewed.Revision == leased.Revision || renewed.Until != reset.UnixMilli() {
		t.Fatalf("renewed isolation: %+v, %v", renewed, err)
	}
	checkStale(live, renewed)
}

func TestFailoverProbeReleaseAndFailure(t *testing.T) {
	s, c := chatHealthServer(t)
	ctx, now := t.Context(), time.Now().UTC().Truncate(time.Millisecond)
	quota, _ := c.Scope("quota", "M")
	route, _ := c.Scope("route", "M")
	if err := s.CoolChat(ctx, quota, "quota_exhausted", now, now, true); err != nil {
		t.Fatal(err)
	}
	if err := s.CoolChat(ctx, route, "transport", now, now, false); err != nil {
		t.Fatal(err)
	}
	admit := func() ChatProbe {
		t.Helper()
		ok, p, err := s.AdmitChat(ctx, c, "M", now, true, time.Minute)
		if err != nil || !ok || len(p.local) != 1 || len(p.durable) != 1 {
			t.Fatalf("expected both due scopes: %+v, %v", p, err)
		}
		return p
	}
	p := admit()
	if err := s.FinishChatProbe(ctx, p, ChatProbeReleased, now); err != nil {
		t.Fatal(err)
	}
	next := admit()
	if next.id == p.id || next.durable[0].Revision != p.durable[0].Revision || next.local[0].Revision != p.local[0].Revision {
		t.Fatal("an unused probe must release both claims without extending cooldown")
	}
	// A repeated route failure already installs its own new revision and retry hint.
	if err := s.CoolChat(ctx, route, "upstream_unavailable", now, now.Add(time.Minute), false); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishChatProbe(ctx, next, ChatProbeFailed, now); err != nil {
		t.Fatal(err)
	}
	local := s.ChatHealth.local[route]
	if local.Failures != 2 || local.Reason != "upstream_unavailable" || local.Until != now.Add(time.Minute).UnixMilli() {
		t.Fatalf("fresh route evidence overwritten: %+v", local)
	}
	var row ChatIsolation
	if err := s.DB.Take(&row, "scope = ?", quota).Error; err != nil || row.Failures != 2 || row.Reason != "quota_exhausted" || row.Until != now.Add(30*time.Minute).UnixMilli() || row.Probe != "" {
		t.Fatalf("failed quota probe: %+v, %v", row, err)
	}
}

func TestFailoverDiscoveryDuringRefresh(t *testing.T) {
	s := &Server{DirectBackendDB: newTestDirectBackendDB(t)}
	b := testBackend("A", 0, 1, "M")
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if err := s.LoadDirectBackends(); err != nil {
			t.Error(err)
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer up.Close()
	b.BaseURL = up.URL
	if err := s.DirectBackendDB.Save(b); err != nil {
		t.Fatal(err)
	}
	if err := s.LoadDirectBackends(); err != nil {
		t.Fatal(err)
	}
	old := registryBackend(t, s, "A")
	s.directHealthCheckOnce(2 * time.Second)
	live := registryBackend(t, s, "A")
	if live == old || live.IsHealthy() || s.GetAllModels()[0].Direct.Healthy != 0 {
		t.Fatal("registry refresh lost the in-flight discovery failure")
	}
	b.APIKey = "rotated"
	if err := s.DirectBackendDB.Save(b); err != nil {
		t.Fatal(err)
	}
	if err := s.LoadDirectBackends(); err != nil {
		t.Fatal(err)
	}
	old.SetHealthy(false)
	old.IncrFailures()
	stale, _ := old.ChatCandidate("M")
	route, _ := stale.Scope("route", "M")
	if err := s.CoolChat(t.Context(), route, "deployment_unavailable", time.Now(), time.Time{}, false); err != nil {
		t.Fatal(err)
	}
	if view := s.DirectBackendViews("M")[0]; !view.Healthy || view.InCooldown {
		t.Fatal("old probe or request affected a new credential generation")
	}
}

func TestFailoverMarketplaceRouteCooldown(t *testing.T) {
	s := &Server{DirectBackendDB: newTestDirectBackendDB(t)}
	for _, id := range []string{"A", "B"} {
		if err := s.DirectBackendDB.Save(testBackend(id, 0, 1, "M", "other")); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.LoadDirectBackends(); err != nil {
		t.Fatal(err)
	}
	c, _ := registryBackend(t, s, "A").ChatCandidate("M")
	route, _ := c.Scope("route", "M")
	if err := s.CoolChat(t.Context(), route, "deployment_unavailable", time.Now(), time.Time{}, false); err != nil {
		t.Fatal(err)
	}
	for _, m := range s.GetAllModels() {
		if m.Direct.Count != 2 || m.Direct.Healthy != map[string]int{"M": 1, "other": 2}[m.Name] {
			t.Fatalf("incorrect model isolation for %s: %+v", m.Name, m.Direct)
		}
	}
}

func TestFailoverDiscoveryKeepsInferenceIsolation(t *testing.T) {
	s, c := chatHealthServer(t)
	s.DirectBackendDB = NewDirectBackendDB(s.DB)
	var polls atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/v1/models" {
			t.Errorf("unexpected health request: %s %s", r.Method, r.URL.Path)
		}
		polls.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer up.Close()
	d := testBackend("A", 0, 1, "M")
	d.BaseURL = up.URL + "/v1"
	if err := s.DirectBackendDB.Save(d); err != nil {
		t.Fatal(err)
	}
	if err := s.LoadDirectBackends(); err != nil {
		t.Fatal(err)
	}
	ctx, now := t.Context(), time.Now()
	scope, _ := c.Scope("quota", "M")
	if err := s.CoolChat(ctx, scope, "quota_exhausted", now, now.Add(time.Hour), true); err != nil {
		t.Fatal(err)
	}
	b := registryBackend(t, s, "A")
	b.SetHealthy(false)
	b.IncrFailures()
	s.directHealthCheckOnce(time.Second)
	if err := s.LoadDirectBackends(); err != nil {
		t.Fatal(err)
	}
	if polls.Load() != 1 || !registryBackend(t, s, "A").IsHealthy() {
		t.Fatal("Direct endpoint failed to recover through /models and inventory reload")
	}
	if live := registryBackend(t, s, "A"); !live.InCooldown() || live.GetFailures() != 1 {
		t.Fatal("discovery reset the inference cooldown")
	}
	if ok, _, err := s.AdmitChat(ctx, c, "M", now, true, time.Minute); err != nil || ok {
		t.Fatalf("discovery reopened inference quota: admitted=%t, err=%v", ok, err)
	}
}
