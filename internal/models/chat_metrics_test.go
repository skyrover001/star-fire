package models

import (
	"context"
	"fmt"
	"maps"
	"math"
	"slices"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
	configs "star-fire/config"
	"star-fire/pkg/public"
)

type chatSQLCounter struct {
	logger.Interface
	statements int
}

func (c *chatSQLCounter) Trace(context.Context, time.Time, func() (string, int64), error) {
	c.statements++
}

func TestChatFingerprintWrites(t *testing.T) {
	db := openChatTestDB(t)
	counter := &chatSQLCounter{Interface: db.Logger}
	store := NewClientFingerprintDB(db.Session(&gorm.Session{Logger: counter}))
	check := func(write func(string, string, string) error, client, status, owner string) {
		t.Helper()
		counter.statements = 0
		if err := write("attempt", client, status); err != nil {
			t.Fatal(err)
		}
		if counter.statements != 1 {
			t.Errorf("%s: %d SQL statements, want one", status, counter.statements)
		}
		var got ClientFingerprint
		if err := db.Where("fingerprint = ?", "attempt").Take(&got).Error; err != nil || got.ClientID != owner || got.Status != status {
			t.Fatalf("%s: got %+v, want owner %q, err=%v", status, got, owner, err)
		}
	}
	check(store.SaveFingerprint, "a", "preparing", "a")
	check(store.UpdateFingerprint, "a", "transmitting", "a")
	check(store.UpdateFingerprint, "b", "completed", "a")
	check(store.UpdateFingerprint, "b", "completed", "a")
	check(store.SaveFingerprint, "b", "preparing", "b")
	if err := store.DeleteFingerprint("attempt"); err != nil {
		t.Fatal(err)
	}
	check(store.UpdateFingerprint, "c", "transmitting", "c")
}

func TestChatIncomeAggregation(t *testing.T) {
	db := openChatTestDB(t)
	if err := db.AutoMigrate(&Client{}, &TokenUsage{}); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	for _, id := range []string{"a", "b", "direct:a", "", "other"} {
		owner := "owner"
		if id == "other" {
			owner = "someone-else"
		}
		if err := db.Create(&Client{ID: id, UserID: owner, RegisterTime: now}).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Create(&TokenUsage{ClientID: id, Timestamp: now, IPPM: 2, CIPPM: .5, OPPM: 6,
			InputTokens: 1000, CachedTokens: 400, OutputTokens: 200, TotalTokens: 1200}).Error; err != nil {
			t.Fatal(err)
		}
	}
	counter := &chatSQLCounter{Interface: db.Logger}
	shared := db.Session(&gorm.Session{Logger: counter})
	store := &TokenUsageDB{shared}
	check := func(clients *ClientDB, owner string, want float64) {
		t.Helper()
		counter.statements = 0
		got, err := store.GetTotalIncomeByUserID(owner, clients)
		amount, ok := got.(float64)
		if err != nil || !ok || math.Abs(amount-want) > 1e-12 {
			t.Fatalf("%s: income=%v, want %v, err=%v", owner, got, want, err)
		}
		if clients.db == shared && counter.statements != 1 {
			t.Errorf("%s: %d SQL statements for income, want one", owner, counter.statements)
		}
	}
	check(&ClientDB{shared}, "owner", .0052)
	check(&ClientDB{shared}, "absent", 0)
	separate := NewClientDB(openChatTestDB(t))
	if err := separate.SaveClient(&Client{ID: "b", UserID: "owner", RegisterTime: now}); err != nil {
		t.Fatal(err)
	}
	check(separate, "owner", .0026)
}

func TestChatRoutingMetrics(t *testing.T) {
	old := configs.Config
	t.Cleanup(func() { configs.Config = old })
	configs.Config = configs.Configuration{
		LBWeightCapacity: .5, LBWeightStability: .25, LBWeightService: .25,
		LBCandidateCount: 1, LBBalancedMinScore: .65, VIPMaxConnections: 5,
		DirectBackendsEnabled: true,
	}
	for _, count := range []int{10, 100} {
		t.Run(fmt.Sprint(count), func(t *testing.T) {
			db := openChatTestDB(t)
			if err := db.AutoMigrate(&User{}, &ClientStats{}, &TokenUsage{}); err != nil {
				t.Fatal(err)
			}
			s := newM2Server(t)
			s.UserDB, s.ClientStatsDB, s.TokenUsageDB = &UserDB{db}, &ClientStatsDB{db}, &TokenUsageDB{db}
			nodes := make(map[string]*Client, count)
			var owners []User
			for i := range count {
				id := fmt.Sprint(i / 2)
				if i%2 == 0 {
					owners = append(owners, User{ID: id, Username: id, ContributorMembership: MembershipVIP})
				}
				c := m2Client(fmt.Sprint(i), 1, 1)
				c.UserID, c.ControlConn = id, &websocket.Conn{}
				c.SetCachedScores(0, 0)
				nodes[c.ID] = c
			}
			s.clients.Store(map[string]map[string]*Client{"m1": nodes})
			a, b := nodes["0"], nodes["1"]
			// Cached history deliberately ranks B first, unlike the online data.
			a.SetCachedScores(.5, .5)
			b.SetCachedScores(1, 1)
			now := time.Now()
			stats := []ClientStats{
				{ClientID: a.ID, TotalOnlineSeconds: 3600, LastOnlineAt: now},
				{ClientID: b.ID, TotalOnlineSeconds: 3600, DisconnectCount: 1, LastOnlineAt: now},
			}
			usage := []TokenUsage{
				{ClientID: a.ID, TotalTokens: 100000, Timestamp: now.Add(-time.Hour)},
				{ClientID: b.ID, TotalTokens: 50000, Timestamp: now.Add(-time.Hour)},
				{ClientID: b.ID, TotalTokens: 50000, Timestamp: now.Add(time.Hour)},
			}
			for _, data := range []any{&owners, &stats, &usage} {
				if err := db.Create(data).Error; err != nil {
					t.Fatal(err)
				}
			}
			type reads struct{ batches, ownerIDs, stats, tokens, rechecks int }
			var got reads
			observe := func(tx *gorm.DB) {
				if tx.Statement.Context != t.Context() {
					t.Errorf("%s read lost request context", tx.Statement.Table)
				}
				switch tx.Statement.Table {
				case "users":
					if _, ok := tx.Statement.Dest.(*User); ok {
						got.rechecks++
					} else {
						got.batches++
						got.ownerIDs += len(tx.Statement.Vars)
					}
				case "client_stats":
					got.stats++
				case "token_usages":
					got.tokens++
				}
			}
			if err := db.Callback().Query().After("gorm:query").Register("test:metrics", observe); err != nil {
				t.Fatal(err)
			}
			if err := db.Callback().Row().After("gorm:row").Register("test:metrics", observe); err != nil {
				t.Fatal(err)
			}
			for _, mode := range []string{"stability", "balanced", "cost", "offline"} {
				got = reads{}
				configs.Config.LBScoreOffline = mode == "offline"
				p, err := s.NewChatSelection(t.Context(), "m1", "")
				if err != nil {
					t.Fatal(err)
				}
				p.Routing = mode
				first, next := a, b
				want := reads{1, len(owners), 1, 1, 1}
				if mode == "offline" {
					p.Routing, first, next = "balanced", b, a
					want.stats, want.tokens = 0, 0
				}
				var direct *DirectBackend
				if mode == "cost" {
					direct = &DirectBackend{ID: "d", MaxConns: 5, Models: []*public.Model{{Name: "m1", IPPM: 1, OPPM: 1}}}
					direct.SetHealthy(true)
					p.Direct, next = true, nil
				}
				s.directBackends["m1"] = nil
				if direct != nil {
					s.directBackends["m1"] = []*DirectBackend{direct}
				}
				list := s.ChatCandidates(p)
				if p.Routing == "balanced" && len(list) != 2 {
					t.Fatalf("%s: %d candidates passed the score floor, want 2", mode, len(list))
				}
				before := got
				if s.PickChat(p, list, true) == nil || got != before {
					t.Fatalf("%s: preview failed or issued extra SQL: %+v -> %+v", mode, before, got)
				}
				winner := s.PickChat(p, list, false)
				if winner == nil || winner.Node != first || !s.ReserveChat(p, *winner) {
					t.Fatalf("%s: expected to reserve %s, got %+v", mode, first.ID, winner)
				}
				// At 3/5 occupied the winner is still eligible, but no longer best.
				first.IncrActiveConnections()
				first.IncrActiveConnections()
				retry := s.PickChat(p, s.ChatCandidates(p), false)
				legacy, backend := s.PickLegacyChat(p, nil, nil)
				for range 3 {
					first.ReleaseConnection()
				}
				if retry == nil || retry.Node != next || retry.Direct != direct || legacy != next || backend != direct {
					t.Fatalf("%s: stale load or incorrect price-layer competition, retry=%+v legacy=%p/%p", mode, retry, legacy, backend)
				}
				t.Logf("%s SQL: %+v", mode, got)
				if got != want {
					t.Fatalf("%s: SQL counts %+v, want %+v", mode, got, want)
				}
			}
		})
	}
}

func TestChatMembershipCapacity(t *testing.T) {
	old := configs.Config
	t.Cleanup(func() { configs.Config = old })
	configs.Config.NormalMaxConnections, configs.Config.VIPMaxConnections = 1, 5
	db := openChatTestDB(t)
	s := &Server{UserDB: NewUserDB(db)}
	past, future := time.Now().Add(-time.Hour), time.Now().Add(time.Hour)
	if err := db.Create(&[]User{
		{ID: "vip", Username: "vip", ContributorMembership: MembershipVIP, ContributorMembershipExpireAt: &future},
		{ID: "expired", Username: "expired", ContributorMembership: MembershipSVIP, ContributorMembershipExpireAt: &past},
		{ID: "normal", Username: "normal", Membership: MembershipVIP},
	}).Error; err != nil {
		t.Fatal(err)
	}
	nodes := []*Client{
		{UserID: "vip", ActiveConnections: 4},
		{UserID: "vip", ActiveConnections: 1, MaxConnectionsOverride: 1},
		{UserID: "expired", ActiveConnections: 1},
		{UserID: "normal", ActiveConnections: 1, MaxConnectionsOverride: 5},
		{UserID: "missing", ActiveConnections: 1},
		{UserID: "missing"},
	}
	if got := new(chatMetrics).available(s, slices.Clone(nodes), 0); !slices.Equal(got, []*Client{nodes[0], nodes[5]}) {
		t.Fatalf("wrong candidates for member and node limits: %p", got)
	}
	if err := db.Callback().Query().Before("gorm:query").Register("test:unavailable", func(tx *gorm.DB) { tx.AddError(gorm.ErrInvalidDB) }); err != nil {
		t.Fatal(err)
	}
	if got := new(chatMetrics).available(s, slices.Clone(nodes), 0); !slices.Equal(got, nodes[5:]) {
		t.Fatalf("membership lookup failure did not fall back to ordinary capacity: %p", got)
	}
}

func TestChatScoringIncomeWindow(t *testing.T) {
	db := openChatTestDB(t)
	if err := db.AutoMigrate(&TokenUsage{}); err != nil {
		t.Fatal(err)
	}
	at := time.Now().Truncate(time.Second)
	if err := db.Create(&[]TokenUsage{
		{ClientID: "a", TotalTokens: 10, Timestamp: at.Add(-time.Hour)},
		{ClientID: "a", TotalTokens: 20, Timestamp: at},
		{ClientID: "a", TotalTokens: 30, Timestamp: at.Add(time.Hour)},
		{ClientID: "direct:a", TotalTokens: 40, Timestamp: at},
		{TotalTokens: 50, Timestamp: at},
	}).Error; err != nil {
		t.Fatal(err)
	}
	ids := []string{"a", "direct:a", ""}
	if got, err := totalTokensByClientIDs(db, ids, time.Time{}, at); err != nil || !maps.Equal(got, map[string]int64{"a": 30}) {
		t.Fatalf("scoring included non-income usage: %v, %v", got, err)
	}
	tdb := &TokenUsageDB{db}
	if got, err := tdb.GetTotalTokensByClientIDs(ids, time.Time{}); err != nil || !maps.Equal(got, map[string]int64{"a": 60, "direct:a": 40, "": 50}) {
		t.Fatalf("public aggregate changed: %v, %v", got, err)
	}
}
