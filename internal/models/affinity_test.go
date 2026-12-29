package models

import (
	"container/list"
	"fmt"
	"sync"
	"testing"
	"time"
)

func TestUnifiedAffinityLeaseAndLateWinner(t *testing.T) {
	s := newTestAffinity(time.Hour, time.Minute, 100)
	a := AffinityEntry{ClientID: "direct:A", IsDirect: true}
	b := AffinityEntry{ClientID: "B", RouteID: "r", Generation: "1"}
	s.ConfirmSupply("k", AffinityEntry{}, a, false, false, 2)
	a, _ = s.Peek("k")
	s.MarkSupplyLease("k", &a, AffinityDiversion{At: time.Now()})
	s.ConfirmSupply("k", a, b, false, false, 2)
	leased, _ := s.Peek("k")
	if !leased.sameSupply(a) || leased.Fallback != b.target() {
		t.Fatalf("temporary fallback did not retain both targets: %+v", leased)
	}
	s.ConfirmSupply("k", leased, b, true, false, 2)
	s.ConfirmSupply("k", a, a, true, false, 2)
	if v, _ := s.Peek("k"); !v.sameSupply(b) {
		t.Fatal("late completion displaced B")
	}
	for _, low := range []bool{true, false, true, true} {
		observed, _ := s.Peek("k")
		if !s.ConfirmSupply("k", observed, b, false, low, 2) {
			t.Fatal("binding lost too early")
		}
	}
	if _, ok := s.Peek("k"); ok {
		t.Fatal("consecutive misses retained binding")
	}
}

func TestUnifiedAffinityFallbackLease(t *testing.T) {
	s := newTestAffinity(time.Hour, time.Minute, 100)
	now := time.Unix(100, 0)
	s.now = func() time.Time { return now }
	a := AffinityEntry{ClientID: "direct:A", IsDirect: true, Generation: "1"}
	b := AffinityEntry{ClientID: "B", RouteID: "r", Generation: "1"}
	s.ConfirmSupply("k", AffinityEntry{}, a, false, false, 0)
	original, _ := s.Get("k")
	deadline := s.MarkSupplyLease("k", &original, AffinityDiversion{At: now, CountRateLimit: true})
	s.ConfirmSupply("k", original, b, false, false, 0)
	now = now.Add(30 * time.Second)
	leased, _ := s.Get("k")
	if !s.MarkSupplyLease("k", &leased, AffinityDiversion{At: now}).Equal(deadline) || !deadline.Equal(time.Unix(160, 0)) {
		t.Fatal("another diversion extended the lease")
	}
	s.ConfirmSupply("k", leased, b, false, false, 0)
	current, _ := s.Get("k")
	if !current.sameSupply(a) || current.Fallback != b.target() || current.FallbackSuccesses != 2 {
		t.Fatalf("one 429 promoted or lost the fallback: %+v", current)
	}
	if !s.ConfirmSupply("k", current, a, false, false, 0) {
		t.Fatal("A did not recover")
	}
	recovered, _ := s.Get("k")
	if recovered.LeaseUntil != 0 || recovered.Fallback.ClientID != "" || recovered.RateLimitFailures != 0 || recovered.FallbackSuccesses != 0 {
		t.Fatalf("retained evidence after recovery: %+v", recovered)
	}
	s.MarkSupplyLease("k", &recovered, AffinityDiversion{At: now})
	s.ConfirmSupply("k", recovered, b, false, false, 0)
	now = now.Add(time.Minute)
	leased, _ = s.Get("k")
	s.MarkSupplyLease("k", &leased, AffinityDiversion{At: now})
	s.ConfirmSupply("k", leased, b, false, false, 0)
	if v, _ := s.Peek("k"); !v.sameSupply(b) || v.LeaseUntil != 0 || v.Fallback.ClientID != "" {
		t.Fatalf("expired lease kept the unavailable primary: %+v", v)
	}
}

func TestUnifiedAffinityFallbackRevisions(t *testing.T) {
	s := newTestAffinity(time.Hour, time.Minute, 100)
	a := AffinityEntry{ClientID: "direct:A", IsDirect: true}
	b := AffinityEntry{ClientID: "B", RouteID: "r", Generation: "1"}
	c := b
	c.Generation = "2"
	s.ConfirmSupply("k", AffinityEntry{}, a, false, false, 0)
	original, _ := s.Peek("k")
	s.MarkSupplyLease("k", &original, AffinityDiversion{At: time.Now()})
	s.ConfirmSupply("k", original, b, false, false, 0)
	leased, _ := s.Peek("k")
	s.ConfirmSupply("k", original, c, true, false, 0)
	s.ConfirmSupply("k", original, a, false, false, 0)
	if until := s.MarkSupplyLease("k", &original, AffinityDiversion{At: time.Now(), CountRateLimit: true}); !until.IsZero() {
		t.Fatal("stale failure replaced the current observation")
	}
	s.RecordSupplyFallbackFailure("k", leased, c)
	if v, _ := s.Peek("k"); v != leased {
		t.Fatalf("stale winner or failure changed the fallback: %+v", v)
	}
	afterFailure := s.RecordSupplyFallbackFailure("k", leased, b)
	s.ConfirmSupply("k", leased, b, false, false, 0)
	if v, _ := s.Peek("k"); v.Fallback.ClientID != "" || v.FallbackSuccesses != 0 {
		t.Fatalf("late B success undid its failure: %+v", v)
	}
	s.ConfirmSupply("k", afterFailure, c, false, false, 0)
	s.RecordSupplyFallbackFailure("k", leased, b)
	if v, _ := s.Peek("k"); v.Fallback != c.target() || v.FallbackSuccesses != 1 {
		t.Fatalf("lost next successful dispatch: %+v", v)
	}
}

func TestUnifiedAffinityRatePromotion(t *testing.T) {
	a := AffinityEntry{ClientID: "A", RouteID: "r", Generation: "1"}
	b := AffinityEntry{ClientID: "direct:B", IsDirect: true, Generation: "1"}
	for _, test := range []string{"same", "changed-generation", "interrupted", "outside-window"} {
		t.Run(test, func(t *testing.T) {
			s := newTestAffinity(time.Hour, 15*time.Minute, 100)
			now := time.Unix(100, 0)
			s.now = func() time.Time { return now }
			s.ConfirmSupply("k", AffinityEntry{}, a, false, false, 0)
			original, _ := s.Get("k")
			s.MarkSupplyLease("k", &original, AffinityDiversion{At: now, CountRateLimit: true})
			s.ConfirmSupply("k", original, b, false, false, 0)
			leased, _ := s.Get("k")
			winner := b
			switch test {
			case "changed-generation":
				winner.Generation = "2"
			case "interrupted":
				leased = s.RecordSupplyFallbackFailure("k", leased, b)
			case "outside-window":
				now = now.Add(10 * time.Minute)
			}
			s.MarkSupplyLease("k", &leased, AffinityDiversion{At: now, CountRateLimit: true})
			s.ConfirmSupply("k", leased, winner, false, false, 0)
			v, _ := s.Peek("k")
			st := s.Stats()
			if test == "same" {
				if !v.sameSupply(b) || v.LeaseUntil != 0 || v.RateLimitFailures != 0 || v.Fallback.ClientID != "" || st.Promotions != 1 || st.Rebinds != 1 {
					t.Fatalf("missing promotion or inherited lease: %+v stats=%+v", v, st)
				}
			} else if !v.sameSupply(a) || v.Fallback != winner.target() || v.FallbackSuccesses != 1 || st.Promotions != 0 || st.Rebinds != 0 {
				t.Fatalf("promotion without stable evidence: %+v stats=%+v", v, st)
			}
			if st.Hits != 2 || st.SuccessfulHits != 0 || st.TemporaryFallbacks != 2 || s.Stats() != (AffinityStats{}) {
				t.Fatalf("incorrect lookup and handoff counters: %+v", st)
			}
		})
	}
}

func TestUnifiedAffinityLatePrimary(t *testing.T) {
	s := newTestAffinity(time.Hour, time.Minute, 100)
	now := time.Unix(100, 0)
	s.now = func() time.Time { return now }
	a := AffinityEntry{ClientID: "direct:A", IsDirect: true}
	b := AffinityEntry{ClientID: "B", RouteID: "r", Generation: "1"}
	s.ConfirmSupply("k", AffinityEntry{}, a, false, false, 0)
	for turn := int32(1); turn <= 2; turn++ {
		before, _ := s.Peek("k")
		failed := before
		s.MarkSupplyLease("k", &failed, AffinityDiversion{At: now, CountRateLimit: true})
		if s.ConfirmSupply("k", before, a, false, true, 1) {
			t.Fatal("pre-failure completion was accepted as recovery")
		}
		if got, ok := s.Peek("k"); !ok || got.RateLimitFailures != turn || got.LeaseUntil != time.Unix(160, 0).UnixNano() {
			t.Fatalf("late A cleared evidence or extended the lease on turn %d: %+v", turn, got)
		}
		s.ConfirmSupply("k", failed, b, false, false, 0)
		now = now.Add(time.Second)
	}
	if got, _ := s.Peek("k"); !got.sameSupply(b) || s.Stats().Promotions != 1 {
		t.Fatalf("lost the successful handoff: %+v", got)
	}
}

func TestUnifiedAffinityRecoveryStats(t *testing.T) {
	s := newTestAffinity(time.Hour, time.Minute, 100)
	a := AffinityEntry{ClientID: "A", RouteID: "r", Generation: "1"}
	s.ConfirmSupply("k", AffinityEntry{}, a, false, false, 0)
	observed, _ := s.Get("k")
	s.MarkSupplyLease("k", &observed, AffinityDiversion{At: time.Now()})
	s.ConfirmSupply("k", observed, a, false, true, 2)
	current, _ := s.Get("k")
	s.ConfirmSupply("k", current, a, false, true, 2)
	s.ConfirmSupply("k", observed, a, false, true, 2)
	if got := s.Stats(); got != (AffinityStats{Hits: 2, SuccessfulHits: 2, Recoveries: 1, MissDeletes: 1}) || s.Stats() != (AffinityStats{}) {
		t.Fatalf("last measured miss is still a completed hit: %+v", got)
	}
}

func TestUnifiedAffinityStaleFallback(t *testing.T) {
	for _, scenario := range []string{"renew", "rebind-and-return", "expired"} {
		t.Run(scenario, func(t *testing.T) {
			s := newTestAffinity(time.Hour, time.Minute, 100)
			now := time.Now()
			s.now = func() time.Time { return now }
			a := AffinityEntry{ClientID: "node", RouteID: "engine", Generation: "v1"}
			b := AffinityEntry{ClientID: "direct:B", IsDirect: true}
			s.ConfirmSupply("k", AffinityEntry{}, a, false, false, 0)
			stale, _ := s.Get("k")
			if scenario == "rebind-and-return" {
				s.ConfirmSupply("k", stale, b, true, false, 0)
			}
			current, _ := s.Get("k")
			s.ConfirmSupply("k", current, a, true, false, 0)
			if scenario == "expired" {
				now = now.Add(time.Hour)
			}
			s.ConfirmSupply("k", stale, b, true, false, 0)
			if got, ok := s.Peek("k"); ok != (scenario != "expired") || ok && !got.sameSupply(a) {
				t.Fatalf("late migration overwrote the current binding: %+v", got)
			}
		})
	}
}

func TestUnifiedAffinityConcurrentFeedback(t *testing.T) {
	s := newTestAffinity(time.Hour, time.Minute, 100)
	a := AffinityEntry{ClientID: "node", RouteID: "engine", Generation: "v1"}
	s.ConfirmSupply("k", AffinityEntry{}, a, false, false, 0)
	observed, _ := s.Get("k")
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s.ConfirmSupply("k", observed, a, false, true, 9)
		}()
	}
	wg.Wait()
	s.MarkSupplyLease("k", &observed, AffinityDiversion{At: time.Now()})
	current, _ := s.Get("k")
	if current.MissCount != 8 || current.LeaseUntil != 0 {
		t.Fatalf("lost feedback or stale failure leased a renewal: %+v", current)
	}
	a.Generation = "v2"
	s.ConfirmSupply("k", current, a, true, false, 0)
	s.MarkSupplyLease("k", &current, AffinityDiversion{At: time.Now()})
	if got, _ := s.Peek("k"); got.LeaseUntil != 0 || !got.sameSupply(a) || got.MissCount != 0 {
		t.Fatalf("stale failure affected a new generation: %+v", got)
	}
}

func newTestAffinity(ttl, lease time.Duration, maxEntries int) *memoryAffinityStore {
	s := &memoryAffinityStore{
		ttl:         ttl,
		lease:       lease,
		maxPerShard: maxEntries / affinityShards,
		done:        make(chan struct{}),
		now:         time.Now,
	}
	if s.maxPerShard < 1 {
		s.maxPerShard = 1
	}
	for i := 0; i < affinityShards; i++ {
		s.shards[i] = &affinityShard{
			m:   make(map[string]*list.Element),
			lru: list.New(),
		}
	}
	return s
}

func TestAffinityTouchGet(t *testing.T) {
	s := newTestAffinity(50*time.Millisecond, time.Second, 1000)
	defer s.Close()
	now := time.Now()
	s.now = func() time.Time { return now }

	s.Touch("k1", "c1", false)
	e, ok := s.Get("k1")
	if !ok || e.ClientID != "c1" {
		t.Fatalf("expected hit c1, got %+v ok=%v", e, ok)
	}
	// 滑动续期：touch 后 TTL 重置
	now = now.Add(30 * time.Millisecond)
	s.Touch("k1", "c1", false)
	now = now.Add(30 * time.Millisecond)
	if _, ok := s.Get("k1"); !ok {
		t.Fatalf("expected sliding renewal to keep entry alive")
	}
	// 过期
	now = now.Add(40 * time.Millisecond)
	if _, ok := s.Get("k1"); ok {
		t.Fatalf("expected miss after TTL expiry")
	}
}

func TestFailoverAffinityFirstFailure(t *testing.T) {
	s := newTestAffinity(time.Hour, time.Minute, 1000)
	defer s.Close()
	start := time.Now()
	now := start
	s.now = func() time.Time { return now }
	s.ConfirmChatRoute("session", "A", "a", "v1")
	if entry, ok := s.Peek("session"); !ok || entry.RouteID != "a" || entry.Generation != "v1" {
		t.Fatal("route not saved with the winner")
	}
	s.MarkLeaseAt("session", "A", start)
	now = now.Add(45 * time.Second)
	s.MarkLeaseAt("session", "A", now)
	if s.ConfirmChatWinner("session", "B") {
		t.Fatal("fallback reported a cache affinity hit")
	}
	if e, _ := s.Get("session"); e.ClientID != "A" || e.LeaseUntil != start.Add(time.Minute).UnixNano() {
		t.Fatalf("first lease lost: %+v", e)
	}
	if !s.ConfirmChatWinner("session", "A") || !s.LeaseExpired("session") {
		t.Fatal("recovered target did not clear its lease")
	}
	s.MarkLeaseAt("session", "A", now)
	now = now.Add(time.Minute)
	s.ConfirmChatWinner("session", "B")
	s.MarkLeaseAt("session", "A", now)
	if e, _ := s.Get("session"); e.ClientID != "B" || e.LeaseUntil != 0 {
		t.Fatalf("stale failure leased the new winner: %+v", e)
	}
}

func TestAffinityLease(t *testing.T) {
	s := newTestAffinity(time.Minute, 50*time.Millisecond, 1000)
	defer s.Close()

	s.Touch("k1", "c1", false)
	if !s.LeaseExpired("k1") {
		t.Fatalf("no lease set → should be expired")
	}
	s.MarkLease("k1")
	if s.LeaseExpired("k1") {
		t.Fatalf("lease active → should not be expired")
	}
	time.Sleep(60 * time.Millisecond)
	if !s.LeaseExpired("k1") {
		t.Fatalf("lease should expire after duration")
	}
	// Touch 换目标时清零 lease
	s.MarkLease("k1")
	s.Touch("k1", "c2", false)
	if !s.LeaseExpired("k1") {
		t.Fatalf("Touch with new target should clear lease")
	}
}

func TestAffinityMiss(t *testing.T) {
	s := newTestAffinity(time.Minute, time.Second, 1000)
	defer s.Close()

	s.Touch("k1", "c1", false)
	if v := s.RecordMiss("k1"); v != 1 {
		t.Fatalf("expected 1, got %d", v)
	}
	if v := s.RecordMiss("k1"); v != 2 {
		t.Fatalf("expected 2, got %d", v)
	}
	// Touch 换目标时清零 MissCount
	s.Touch("k1", "c2", false)
	if v := s.RecordMiss("k1"); v != 1 {
		t.Fatalf("expected reset to 1, got %d", v)
	}
}

func TestAffinityLRU(t *testing.T) {
	// maxEntries=64 → 2/片
	s := newTestAffinity(time.Minute, time.Second, 64)
	defer s.Close()
	for i := 0; i < 128; i++ {
		s.Touch(string(rune('a'+i%26))+string(rune('0'+i/26)), "c", false)
	}
	if n := s.Len(); n > 64 {
		t.Fatalf("expected Len<=64, got %d", n)
	}
}

func TestAffinityConcurrent(t *testing.T) {
	s := newTestAffinity(time.Minute, time.Second, 1000)
	defer s.Close()
	var wg sync.WaitGroup
	for g := 0; g < 16; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < 1000; i++ {
				key := string(rune('a'+g)) + string(rune('0'+i%10))
				s.Touch(key, "c", false)
				s.Get(key)
				if i%7 == 0 {
					s.MarkLease(key)
					s.LeaseExpired(key)
				}
				if i%11 == 0 {
					s.RecordMiss(key)
				}
				if i%13 == 0 {
					s.Delete(key)
				}
			}
		}(g)
	}
	wg.Wait()
}

func TestAffinityJanitor(t *testing.T) {
	s := newTestAffinity(30*time.Millisecond, time.Second, 1000)
	// 手动启动 janitor 用短周期
	go func() {
		ticker := time.NewTicker(20 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-s.done:
				return
			case <-ticker.C:
				now := time.Now().UnixNano()
				for _, sh := range s.shards {
					sh.mu.Lock()
					for e := sh.lru.Back(); e != nil; {
						prev := e.Prev()
						n := e.Value.(*affinityNode)
						if n.entry.ExpireAt <= now {
							delete(sh.m, n.key)
							sh.lru.Remove(e)
						}
						e = prev
					}
					sh.mu.Unlock()
				}
			}
		}
	}()
	defer s.Close()

	s.Touch("k1", "c1", false)
	time.Sleep(80 * time.Millisecond)
	if n := s.Len(); n != 0 {
		t.Fatalf("expected janitor to clear expired entries, Len=%d", n)
	}
}

func TestAffinityStats(t *testing.T) {
	// maxEntries=32 → maxPerShard=1，写 2 条触发 LRU 逐出
	s := newTestAffinity(time.Minute, time.Second, affinityShards)
	defer s.Close()

	// 命中
	s.Touch("k1", "c1", false)
	if _, ok := s.Get("k1"); !ok {
		t.Fatal("expected hit")
	}
	// 回迁（换目标）
	s.Touch("k1", "c2", false)
	// 实测失效删除
	s.Delete("k1")
	// LRU 逐出：maxPerShard=1，写 64 条保证同片 ≥2 条触发逐出
	for i := 0; i < 64; i++ {
		s.Touch(fmt.Sprintf("k%d", i), "c1", false)
	}

	st := s.Stats()
	if st.Hits != 1 {
		t.Fatalf("expected 1 hit, got %d", st.Hits)
	}
	if st.Rebinds != 1 {
		t.Fatalf("expected 1 rebind, got %d", st.Rebinds)
	}
	if st.MissDeletes != 1 {
		t.Fatalf("expected 1 miss delete, got %d", st.MissDeletes)
	}
	if st.Evictions < 1 {
		t.Fatalf("expected >=1 eviction, got %d", st.Evictions)
	}
	// 读取即清零
	st2 := s.Stats()
	if st2.Hits != 0 || st2.Rebinds != 0 || st2.MissDeletes != 0 {
		t.Fatalf("expected Stats to reset counters, got %+v", st2)
	}
}
