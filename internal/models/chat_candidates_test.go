package models

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"gorm.io/gorm"
	configs "star-fire/config"
	"star-fire/pkg/public"
)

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

func TestChatConcurrentReservations(t *testing.T) {
	old := configs.Config.NormalMaxConnections
	configs.Config.NormalMaxConnections = 5
	t.Cleanup(func() { configs.Config.NormalMaxConnections = old })
	s := newM2Server(t)
	a, b := m2Client("a", 1, 1), m2Client("b", 1, 1)
	a.ControlConn, b.ControlConn = &websocket.Conn{}, &websocket.Conn{}
	b.MaxConnectionsOverride = 3
	s.clients.Store(map[string]map[string]*Client{"m1": {a.ID: a, b.ID: b}})
	candidate := ChatCandidate{Node: b, Model: b.Models[0], Quote: ChatPrice{1, 1, 0}}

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
