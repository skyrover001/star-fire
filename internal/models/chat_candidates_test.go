package models

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"gorm.io/gorm"
	configs "star-fire/config"
	"star-fire/pkg/public"
)

func TestUnifiedAffinitySelection(t *testing.T) {
	s := &Server{}
	cs := []ChatCandidate{
		{Key: "A", BackendID: "direct:A", Direct: &DirectBackend{MaxConns: 10}},
		{Key: "B", BackendID: "direct:B", Direct: &DirectBackend{Priority: 2, MaxConns: 10}},
		{Key: "C", BackendID: "C", Node: &Client{ID: "C"}},
	}
	p := ChatSelection{Routing: "stability", UnifiedAffinity: true, AffinityID: "direct:B", AffinityDirect: true}
	for _, preview := range []bool{false, true} {
		if s.PickChat(p, cs, preview) != &cs[1] {
			t.Fatal("lost direct affinity")
		}
	}
	if s.PickChatRetry(p, cs, "C", true) != &cs[2] {
		t.Fatal("lost explicit retry")
	}
	p.AffinityID, p.AffinityDirect = "C", false
	if s.PickChat(p, cs, false) != &cs[2] {
		t.Fatal("personal binding displaced by direct")
	}
	p.Routing = "cost"
	cs[1].Quote.IPPM, cs[2].Quote.IPPM = 1, 2
	if s.PickChat(p, cs, false) != &cs[0] {
		t.Fatal("personal exceeded cheapest layer")
	}
	p.AffinityID, p.AffinityDirect = "direct:B", true
	if s.PickChat(p, cs, false) != &cs[0] {
		t.Fatal("direct exceeded cheapest layer")
	}
}

func TestUnifiedAffinityFallbackSelection(t *testing.T) {
	s := &Server{}
	for _, kind := range []string{"personal", "direct"} {
		t.Run(kind, func(t *testing.T) {
			cs := []ChatCandidate{
				{Key: "direct:C", BackendID: "direct:C", Direct: &DirectBackend{MaxConns: 10}},
				{Key: "personal:B/r", BackendID: "B", RouteID: "r", Generation: "v1", Node: &Client{ID: "B"}, poolLimit: 10},
				{Key: "direct:A", BackendID: "direct:A", Direct: &DirectBackend{Priority: 3, MaxConns: 10}},
			}
			if kind == "direct" {
				cs[1] = ChatCandidate{Key: "direct:B", BackendID: "direct:B", Direct: &DirectBackend{Priority: 2, MaxConns: 10, affinityGeneration: "v1"}}
			}
			p := ChatSelection{Routing: "stability", UnifiedAffinity: true, SessionKey: "session", AffinityID: "direct:A", AffinityDirect: true, AffinityFallback: cs[1].AffinityTarget().target()}
			for _, preview := range []bool{false, true} {
				if s.PickChat(p, cs, preview) != &cs[2] || s.PickChat(p, cs[:2], preview) != &cs[1] {
					t.Fatal("expected primary, then exact fallback ahead of C")
				}
			}
			if s.PickChatRetry(p, cs, cs[0].Key, true) != &cs[0] || s.PickChatRetry(p, cs[:2], cs[2].Key, false) != nil {
				t.Fatal("fallback bypassed the explicit retry pin")
			}
			p.UnifiedAffinity = false
			if s.PickChat(p, cs[:2], false) != &cs[0] {
				t.Fatal("fallback survived rollback")
			}
			p.UnifiedAffinity, p.Routing = true, "cost"
			cs[1].Quote.IPPM = 2
			if s.PickChatRetry(p, cs[:2], cs[1].Key, true) != &cs[0] {
				t.Fatal("fallback bypassed the cheapest layer")
			}
			p.Routing = "stability"
			p.AffinityFallback.Generation = "old"
			if s.PickChat(p, cs[:2], false) != &cs[0] {
				t.Fatal("replacement inherited stale affinity")
			}
			p.AffinityFallback.Generation = "v1"
			if kind == "direct" {
				for range 9 {
					cs[1].Direct.IncrActive()
				}
			} else {
				cs[1].Node.ActiveConnections = 9
			}
			if s.PickChat(p, cs[:2], false) != &cs[0] {
				t.Fatal("fallback bypassed soft limit")
			}
		})
	}
}

func TestUnifiedAffinityPersonalSoftLimit(t *testing.T) {
	old := configs.Config.AffinitySoftLimitRate
	configs.Config.AffinitySoftLimitRate = 0.9
	t.Cleanup(func() { configs.Config.AffinitySoftLimitRate = old })
	s := &Server{}
	for _, tc := range []struct {
		capacity int
		active   int32
		keep     bool
	}{{2, 1, true}, {5, 4, true}, {10, 9, false}} {
		cs := []ChatCandidate{
			{BackendID: "direct:C", Direct: &DirectBackend{MaxConns: 10}},
			{BackendID: "B", Node: &Client{ID: "B", ActiveConnections: tc.active}, poolLimit: tc.capacity},
		}
		primary := ChatSelection{Routing: "stability", UnifiedAffinity: true, AffinityID: "B"}
		backup := ChatSelection{Routing: "stability", UnifiedAffinity: true, AffinityID: "A", AffinityFallback: cs[1].AffinityTarget().target()}
		want := &cs[0]
		if tc.keep {
			want = &cs[1]
		}
		for _, p := range []ChatSelection{primary, backup} {
			for _, preview := range []bool{false, true} {
				if got := s.PickChat(p, cs, preview); got != want {
					t.Errorf("active=%d/%d primary=%s preview=%t: got %+v, want %s", tc.active, tc.capacity, p.AffinityID, preview, got, want.BackendID)
				}
			}
		}
	}
}

func TestUnifiedAffinityDirectHRW(t *testing.T) {
	s := &Server{}
	var pool []ChatCandidate
	for _, id := range []string{"gpu-01", "gpu-02", "gpu-03", "gpu-04", "backup"} {
		key := "direct:" + id
		pool = append(pool, ChatCandidate{Key: key, BackendID: key, Direct: &DirectBackend{ID: id, MaxConns: 10}})
	}
	pool[4].Direct.Priority = 1
	reversed := slices.Clone(pool)
	slices.Reverse(reversed)
	counts := map[string]int{}
	p := ChatSelection{UserID: "same-user", Model: "M", UnifiedAffinity: true, Routing: "stability"}
	for i := range 512 {
		p.SessionKey = fmt.Sprintf("session-%d", i)
		winner := s.PickChat(p, pool, false)
		if got := s.PickChat(p, reversed, true); got.Key != winner.Key {
			t.Fatalf("preview changed with inventory order: %s vs %s", got.Key, winner.Key)
		}
		if got := s.PickChat(p, pool[1:], false); winner.Key != pool[0].Key && got.Key != winner.Key {
			t.Fatalf("removing an unrelated backend moved %s to %s", winner.Key, got.Key)
		}
		counts[winner.Key]++
	}
	for _, c := range pool[:4] {
		if n := counts[c.Key]; n < 64 || n > 192 || counts[pool[4].Key] != 0 {
			t.Fatalf("unexpected session distribution: %v", counts)
		}
	}
}

func TestUnifiedAffinityDirectHRWConstraints(t *testing.T) {
	s := &Server{}
	p := ChatSelection{Routing: "balanced", UnifiedAffinity: true, SessionKey: "session"}
	cs := []ChatCandidate{
		{Key: "direct:A", BackendID: "direct:A", Direct: &DirectBackend{ID: "A", MaxConns: 10}},
		{Key: "direct:B", BackendID: "direct:B", Direct: &DirectBackend{ID: "B", MaxConns: 10}},
	}
	first := s.PickChat(p, cs, true)
	other := &cs[0]
	if first == other {
		other = &cs[1]
	}
	first.Direct.IncrActive()
	if s.PickChat(p, cs, false) != first {
		t.Fatal("a small load change moved the session")
	}
	legacy := p
	legacy.UnifiedAffinity = false
	noKey := p
	noKey.SessionKey = ""
	if s.PickChat(legacy, cs, false) != other || s.PickChat(noKey, cs, false) != other {
		t.Fatal("disabled or unidentifiable session bypassed load balancing")
	}
	p.AffinityID, p.AffinityDirect = other.BackendID, true
	if s.PickChat(p, cs, false) != other || s.PickChatRetry(p, cs, first.Key, false) != first {
		t.Fatal("lost affinity or explicit retry precedence")
	}
	p.AffinityID = first.BackendID
	for range 8 {
		first.Direct.IncrActive()
	}
	if s.PickChat(p, cs, false) != other {
		t.Fatal("hash selected a soft-limited backend")
	}
	p.Routing = "cost"
	first.Quote.IPPM = 1
	if s.PickChatRetry(p, cs, first.Key, true) != other {
		t.Fatal("escaped the cheapest layer")
	}
}

func TestUnifiedAffinityExactEngine(t *testing.T) {
	s := &Server{}
	n := &Client{ID: "n"}
	cs := []ChatCandidate{
		{BackendID: "direct:A", Direct: &DirectBackend{MaxConns: 1}},
		{BackendID: n.ID, Node: n, RouteID: "other", Generation: "v1"},
		{BackendID: n.ID, Node: n, RouteID: "original", Generation: "v1"},
	}
	p := ChatSelection{Routing: "stability", UnifiedAffinity: true, AffinityID: n.ID, AffinityRoute: "original", AffinityGeneration: "v1"}
	if s.PickChat(p, cs, true) != &cs[2] {
		t.Fatal("lost eligible pinned route behind another engine")
	}
	cs[2].Generation = "v2"
	if s.PickChat(p, cs, false) != &cs[0] {
		t.Fatal("a different engine inherited the old pin over a healthy Direct")
	}
}

func TestChatEngineTurnsAndPreview(t *testing.T) {
	old := configs.Config.LBHRWSubsetSize
	configs.Config.LBHRWSubsetSize = 0
	t.Cleanup(func() { configs.Config.LBHRWSubsetSize = old })
	s := &Server{LoadBalanceAlgorithm: "round-robin", clientRoundRobinIndex: map[string]int{}}
	a, b := &Client{ID: "a"}, &Client{ID: "b"}
	cs := []ChatCandidate{
		{Key: "a/1", BackendID: "a", Node: a},
		{Key: "a/2", BackendID: "a", Node: a},
		{Key: "b", BackendID: "b", Node: b},
	}
	p := ChatSelection{Model: "m"}
	for _, want := range []string{"a/1", "b", "a/2", "b"} {
		for _, preview := range []bool{true, true, false} {
			if got := s.PickChat(p, cs, preview); got == nil || got.Key != want {
				t.Fatalf("preview=%v want %s, got %+v", preview, want, got)
			}
		}
	}
	p.AffinityID = "a"
	if got := s.PickChatRetry(p, cs, "a/2", false); got != &cs[1] {
		t.Fatal("explicit retry lost its route")
	}
	for i := range 4 {
		if got := s.PickChat(p, cs, false); got != &cs[i%2] {
			t.Fatalf("affinity turn %d got %+v", i, got)
		}
	}
	p.Routing = "cost"
	cs[0].Quote.IPPM = 10
	cs[2].Quote.IPPM = 10
	if got := s.PickChatRetry(p, cs, "a/1", true); got != &cs[1] {
		t.Fatal("retry escaped cheapest eligible layer")
	}
}

func TestChatNativePriceAndAffinity(t *testing.T) {
	s := &Server{}
	cs := []ChatCandidate{
		{Key: "direct:A", BackendID: "direct:A", Direct: &DirectBackend{}, Quote: ChatPrice{1, 4, .25}, Format: "responses"},
		{Key: "direct:B", BackendID: "direct:B", Direct: &DirectBackend{Priority: 2}, Quote: ChatPrice{2, 6, .5}, Format: "openai"},
		{Key: "direct:C", BackendID: "direct:C", Direct: &DirectBackend{Priority: 3}, Quote: ChatPrice{2.3, 5.3, .25}, Formats: public.ChatFormats{"openai", "responses"}},
	}
	// B and C have the same weighted input/output price, not identical quotes.
	for _, routing := range []string{"cost", "stability", "balanced"} {
		p := ChatSelection{Routing: routing, UnifiedAffinity: true, SessionKey: "session", AffinityID: "direct:B", AffinityDirect: true, AffinityFallback: cs[0].AffinityTarget().target()}
		want := "direct:C"
		if routing == "cost" {
			want = "direct:A"
		}
		for _, preview := range []bool{true, false} {
			got, mismatch := s.PickTierChat(&p, cs, public.ChatFormats{public.FormatResponses, public.FormatOpenAI}, preview)
			if mismatch || got == nil || got.Key != want {
				t.Fatalf("%s preview=%t: want %s, got %+v, mismatch=%t", routing, preview, want, got, mismatch)
			}
		}
		remaining := slices.DeleteFunc(slices.Clone(cs), func(c ChatCandidate) bool { return c.Key == want })
		if got, mismatch := s.PickTierChat(&p, remaining, public.ChatFormats{public.FormatResponses}, false); got != nil || mismatch {
			t.Fatalf("%s lost slot: changed price or reported conversion failure: %+v, %t", routing, got, mismatch)
		}
		preferred := public.ChatFormats{public.FormatResponses, public.FormatOpenAI}
		got, mismatch := s.PickTierChat(&p, remaining, preferred, false)
		if mismatch || routing == "cost" && got != nil || routing != "cost" && (got == nil || got.Key != "direct:B") {
			t.Fatalf("%s: only a same-price Chat fallback is eligible: %+v, %t", routing, got, mismatch)
		}
		if routing != "cost" {
			// Even on the first pick, a cheaper native backend cannot override B's affinity tier.
			fresh := ChatSelection{Routing: routing, UnifiedAffinity: true, AffinityID: "direct:B", AffinityDirect: true}
			if got, mismatch := s.PickTierChat(&fresh, remaining, preferred, false); mismatch || got == nil || got.Key != "direct:B" {
				t.Fatalf("%s: changed the selected tier for a cheaper native route: %+v, %t", routing, got, mismatch)
			}
		}
	}
}

func TestChatNativeLegacyBalancedAffinity(t *testing.T) {
	old := configs.Config
	t.Cleanup(func() { configs.Config = old })
	configs.Config.LBScoreOffline, configs.Config.LBBalancedMinScore = true, .9
	s := newM2Server(t)
	a, b := m2Client("a", 1, 1), m2Client("b", 2, 2)
	a.ControlConn, b.ControlConn = &websocket.Conn{}, &websocket.Conn{}
	a.SetCachedScores(0, 0)
	b.SetCachedScores(1, 1)
	b.BandwidthMbps = 100
	b.Models[0].UpstreamFormat = public.FormatResponses
	s.clients.Store(map[string]map[string]*Client{"m1": {a.ID: a, b.ID: b}})
	p := ChatSelection{Model: "m1", Routing: "balanced", Cap: ChatPrice{2, 2, 0}}
	// Legacy resolves a prior binding before applying the community score floor.
	bound := s.ResolveChatAffinity(AffinityEntry{ClientID: a.ID}, p)
	if got, _ := s.PickLegacyChat(p, nil, bound); bound != a || got != a {
		t.Fatal("expected the original route to keep A")
	}
	strict := public.ChatFormats{public.FormatResponses}
	if got, mismatch := s.PickLegacyTierChat(&p, nil, bound, strict); got != nil || !mismatch {
		t.Fatalf("lost A's price and upgraded to B: %+v, mismatch=%t", got, mismatch)
	}
	if got, mismatch := s.PickLegacyTierChat(&p, map[string]bool{b.ID: true}, nil, strict); got != nil || mismatch {
		t.Fatalf("unbound low-score A should be ineligible: %+v, mismatch=%t", got, mismatch)
	}
	if got, mismatch := s.PickLegacyTierChat(&p, nil, nil, strict); got == nil || got.Node != b || mismatch {
		t.Fatalf("without the binding only B qualifies: %+v, mismatch=%t", got, mismatch)
	}
}

func TestChatNativeTurnsAndPreview(t *testing.T) {
	old := configs.Config.LBHRWSubsetSize
	configs.Config.LBHRWSubsetSize = 0
	t.Cleanup(func() { configs.Config.LBHRWSubsetSize = old })
	s := &Server{LoadBalanceAlgorithm: "round-robin", clientRoundRobinIndex: map[string]int{}}
	a, b, c := &Client{ID: "a"}, &Client{ID: "b"}, &Client{ID: "c"}
	cs := []ChatCandidate{
		{Key: "a/1", Node: a, Format: "openai"},
		{Key: "a/2", Node: a, Format: "anthropic"},
		{Key: "a/3", Node: a, Format: "openai"},
		{Key: "a/4", Node: a, Format: "openai"},
		{Key: "b/1", Node: b, Format: "openai"},
		{Key: "b/2", Node: b, Format: "responses"},
		{Key: "b/3", Node: b, Format: "responses"},
		{Key: "c", Node: c, Format: "responses"},
		{Key: "d", Node: &Client{ID: "d"}, Format: "responses", Quote: ChatPrice{IPPM: 1}},
		{Key: "e", Node: &Client{ID: "e"}, Format: "responses", Quote: ChatPrice{IPPM: 2}},
	}
	check := func(routing string, pool []ChatCandidate, want string) {
		t.Helper()
		p := ChatSelection{Model: "m", Routing: routing}
		for _, preview := range []bool{true, true, false} {
			if got, mismatch := s.PickTierChat(&p, pool, public.ChatFormats{public.FormatResponses, public.FormatOpenAI}, preview); mismatch || got == nil || got.Key != want {
				t.Fatalf("preview=%t want %s, got %+v, mismatch=%t", preview, want, got, mismatch)
			}
		}
	}
	// Each new request consumes one node turn, including the wrap back to A.
	// A's turn is redirected to B, where only native engines may rotate.
	for _, want := range []string{"b/2", "b/3", "c", "d", "e", "b/2"} {
		check("balanced", cs, want)
	}
	// Neither redirect spent A's Chat turn. Only higher-priced native routes remain.
	remaining := slices.DeleteFunc(slices.Clone(cs), func(route ChatCandidate) bool { return route.Node == b || route.Node == c })
	for _, want := range []string{"a/1", "a/3", "a/4", "a/1"} {
		check("cost", remaining, want)
	}
}

func TestChatAffinityRequiresEligibleGeneration(t *testing.T) {
	s := &Server{}
	n := &Client{ID: "node"}
	cs := []ChatCandidate{
		{Key: "node/a", BackendID: n.ID, Node: n, RouteID: "a", Generation: "v2"},
		{Key: "node/b", BackendID: n.ID, Node: n, RouteID: "b", Generation: "v1"},
	}
	p := ChatSelection{Model: "m", Routing: "cost", AffinityID: n.ID, AffinityRoute: "b", AffinityGeneration: "v1"}
	for _, preview := range []bool{true, false, false} {
		if s.PickChat(p, cs, preview) != &cs[1] {
			t.Fatal("confirmed route was not preferred")
		}
	}
	if s.PickChatRetry(p, cs, "node/a", false) != &cs[0] {
		t.Fatal("affinity overrode an explicit retry")
	}
	cs[1].Generation = "v2"
	if s.PickChat(p, cs, false) != &cs[0] {
		t.Fatal("expired generation retained affinity or hits advanced the turn")
	}
	p.AffinityGeneration, cs[1].Quote.IPPM = "v2", 1
	if s.PickChat(p, cs, false) != &cs[0] {
		t.Fatal("affinity bypassed the cheapest layer")
	}
}

func TestChatPreviewRouting(t *testing.T) {
	a := &Client{ID: "a", UserID: "owner", ActiveConnections: 1, RecentFailures: 10, Latency: 100000}
	b := &Client{ID: "b", UserID: "owner"}
	cs := []ChatCandidate{{BackendID: "a", Node: a, poolLimit: 2}, {BackendID: "b", Node: b, poolLimit: 2}}
	// Uninitialized DB handles catch accidental reads in preview.
	s := &Server{UserDB: &UserDB{}, ClientStatsDB: &ClientStatsDB{}, TokenUsageDB: &TokenUsageDB{}}
	for _, alg := range []string{"min-conn", "smart", "random"} {
		s.LoadBalanceAlgorithm = alg
		p := ChatSelection{Model: "m"}
		first := s.PickChat(p, cs, true)
		if first == nil || (alg != "random" && first.Node != b) || s.PickChat(p, cs, true) != first {
			t.Fatalf("unexpected %s preview: %+v", alg, first)
		}
		p.Routing = "cost"
		if s.PickChat(p, cs, true) != &cs[1] {
			t.Fatal("cost preview ignored quality")
		}
		p.AffinityID = "b"
		b.RecentFailures = 100
		if s.PickChat(p, cs, true) != &cs[1] {
			t.Fatal("preview ignored affinity")
		}
		b.RecentFailures = 0
	}
}

func TestChatLegacyPersonalTolerance(t *testing.T) {
	s := newM2Server(t)
	n := m2Client("node", 1, 1)
	n.ControlConn = &websocket.Conn{}
	s.clients.Store(map[string]map[string]*Client{"m1": {n.ID: n}})
	p := ChatSelection{Model: "m1", Routing: "cost", Cap: ChatPrice{1, 1, 0}, MaxLatency: 50, MinStability: .5}
	for _, tc := range []struct {
		latency   int
		stability float64
		want      bool
	}{{50, .5, true}, {51, .5, false}, {50, .4, false}} {
		n.Latency = tc.latency
		n.SetCachedScores(tc.stability, .9)
		if got, _ := s.PickLegacyChat(p, nil, nil); (got == n) != tc.want {
			t.Errorf("cost pick ignored tolerance: %+v", tc)
		}
		if got := s.ResolveChatAffinity(AffinityEntry{ClientID: n.ID}, p); (got == n) != tc.want {
			t.Errorf("affinity ignored tolerance: %+v", tc)
		}
		m := s.ReserveLegacyChat(p, n)
		if m != nil {
			n.ReleaseConnection()
		}
		if (m != nil) != tc.want || n.GetActiveConnections() != 0 {
			t.Errorf("reservation ignored tolerance or leaked capacity: %+v", tc)
		}
	}
}

func TestChatConcurrentReservations(t *testing.T) {
	old := configs.Config.NormalMaxConnections
	configs.Config.NormalMaxConnections = 5
	t.Cleanup(func() { configs.Config.NormalMaxConnections = old })
	s := newM2Server(t)
	a, b := m2Client("a", 1, 1), m2Client("b", 1, 1)
	a.ControlConn, b.ControlConn = &websocket.Conn{}, &websocket.Conn{}
	b.MaxConnectionsOverride = 3
	s.clients.Store(map[string]map[string]*Client{"m1": {a.ID: a, b.ID: b}})
	candidate := ChatCandidate{Node: b, Model: b.Models[0], Quote: ChatPrice{1, 1, 0}, Format: public.FormatOpenAI, Formats: public.ChatFormats{public.FormatOpenAI}}

	// Hold A inside its final inventory check while independent requests compete for B.
	var wg sync.WaitGroup
	defer wg.Wait()
	checking, resume := make(chan struct{}), make(chan struct{})
	defer close(resume)
	wg.Add(1)
	go func() {
		defer wg.Done()
		if s.reserveClient(a, "m1", nil, func(*public.Model) bool {
			close(checking)
			<-resume
			return false
		}) != nil || a.GetActiveConnections() != 0 {
			t.Error("rejected inventory check consumed a slot")
		}
	}()
	select {
	case <-checking:
	case <-time.After(3 * time.Second):
		t.Fatal("A never reached its inventory check")
	}
	const contenders = 64
	start, result := make(chan struct{}), make(chan bool, contenders)
	for range contenders {
		p, err := s.NewChatSelection(t.Context(), "m1", "")
		if err != nil {
			t.Fatal(err)
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			result <- s.ReserveChat(p, candidate)
		}()
	}
	close(start)
	deadline := time.After(3 * time.Second)
	reserved := 0
	for range contenders {
		select {
		case ok := <-result:
			if ok {
				reserved++
			}
		case <-deadline:
			t.Fatal("A serialized reservations on B")
		}
	}
	if reserved != 3 || b.GetActiveConnections() != 3 {
		t.Fatalf("reserved=%d active=%d, want exactly three slots", reserved, b.GetActiveConnections())
	}
	for range reserved {
		b.ReleaseConnection()
	}
}

func TestChatReservationRechecksAfterMemberRead(t *testing.T) {
	db := openChatTestDB(t)
	s := newM2Server(t)
	s.UserDB = NewUserDB(db)
	if err := db.Create(&User{ID: "owner", Username: "owner", ContributorMembership: MembershipVIP}).Error; err != nil {
		t.Fatal(err)
	}
	old, next := m2Client("a", 1, 1), m2Client("a", 1, 1)
	for _, n := range []*Client{old, next} {
		n.UserID, n.ControlConn = "owner", &websocket.Conn{}
	}
	s.TrackClient(old)
	if !s.PublishClient(old, old.Models, 0, nil) {
		t.Fatal("failed to publish A")
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	p, err := s.NewChatSelection(ctx, "m1", "")
	if err != nil {
		t.Fatal(err)
	}
	list := s.ChatCandidates(p)
	if len(list) != 1 {
		t.Fatalf("unexpected inventory: %+v", list)
	}
	reads := 0
	if err := db.Callback().Query().After("gorm:query").Register("test:reservation", func(tx *gorm.DB) {
		reads++
		if reads == 2 {
			cancel()
			return
		}
		if !s.clientsMu.TryLock() {
			t.Fatal("membership SQL blocked registry writers")
		}
		s.clientsMu.Unlock()
		// Keep the old socket online to ensure the reservation checks identity, not just status.
		s.UntrackClient(old)
		s.TrackClient(next)
		if !s.PublishClient(next, next.Models, 0, nil) {
			t.Fatal("failed to publish replacement")
		}
	}); err != nil {
		t.Fatal(err)
	}
	if s.ReserveChat(p, list[0]) || old.GetActiveConnections() != 0 {
		t.Fatal("reserved the replaced connection")
	}
	if s.ReserveLegacyChat(p, next) != nil || reads != 2 || next.GetActiveConnections() != 0 {
		t.Fatal("cancellation during the final membership read left a reservation")
	}
}

func TestAffinityPeekReadOnly(t *testing.T) {
	s := newTestAffinity(time.Minute, time.Second, 1000)
	now := time.Now()
	s.now = func() time.Time { return now }
	s.Touch("k", "a", false)
	s.MarkLease("k")
	s.RecordMiss("k")
	sh := s.shardFor("k")
	sh.lru.PushFront(&affinityNode{key: "newer"})
	before := *sh.m["k"].Value.(*affinityNode)
	now = now.Add(time.Second)
	if got, ok := s.Peek("k"); !ok || got != before.entry || sh.lru.Back() != sh.m["k"] {
		t.Fatal("peek changed entry or recency")
	}
	now = now.Add(59 * time.Second)
	if _, ok := s.Peek("k"); ok || sh.m["k"] == nil || s.Stats() != (AffinityStats{}) {
		t.Fatal("peek refreshed TTL, evicted expired entry or changed counters")
	}
}
