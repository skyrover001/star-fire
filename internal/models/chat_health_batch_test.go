package models

import (
	"fmt"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
	configs "star-fire/config"
)

func healthCandidates(n int) []ChatCandidate {
	list := make([]ChatCandidate, n)
	for i := range list {
		id := fmt.Sprintf("direct:%d", i)
		list[i] = ChatCandidate{Key: id, BackendID: id, Binding: configs.ChatSupplyBinding{Domain: "test", Provider: "openai", Quota: "shared", Billing: id, Credential: id, CredentialVersion: "1"}}
	}
	return list
}

func TestFailoverBatchHealth(t *testing.T) {
	s, _ := chatHealthServer(t)
	ctx, now := t.Context(), time.Now()
	list := healthCandidates(100)
	list[0].Binding.Quota = "other"
	list[1].Binding.Quota = "other"
	for _, item := range []struct {
		i       int
		kind    string
		persist bool
	}{{0, "route", false}, {2, "quota", true}} {
		scope, _ := list[item.i].Scope(item.kind, "M")
		if err := s.CoolChat(ctx, scope, "quota_exhausted", now, now.Add(time.Minute), item.persist); err != nil {
			t.Fatal(err)
		}
	}
	var queries atomic.Int32
	if err := s.DB.Callback().Query().Before("gorm:query").Register("test:count", func(*gorm.DB) { queries.Add(1) }); err != nil {
		t.Fatal(err)
	}
	got, err := s.FilterChatHealth(ctx, list, "M", now)
	if err != nil || len(got) != 1 || got[0].Key != "direct:1" || queries.Load() != 1 {
		t.Fatalf("preview=%v queries=%d err=%v", got, queries.Load(), err)
	}
}

func TestFailoverHealthSlowRead(t *testing.T) {
	s, c := chatHealthServer(t)
	ctx, now := t.Context(), time.Now()
	blocked, release := make(chan struct{}), make(chan struct{})
	var first atomic.Bool
	if err := s.DB.Callback().Query().After("gorm:query").Register("test:stall", func(*gorm.DB) {
		if first.CompareAndSwap(false, true) {
			close(blocked)
			<-release
		}
	}); err != nil {
		t.Fatal(err)
	}
	result := make(chan bool, 1)
	go func() { ok, _, err := s.AdmitChat(ctx, c, "M", now, true, time.Minute); result <- ok || err != nil }()
	<-blocked
	finished := make(chan error, 1)
	go func() {
		scope, _ := c.Scope("quota", "M")
		finished <- s.CoolChat(ctx, scope, "quota_exhausted", now, now.Add(time.Hour), true)
	}()
	select {
	case err := <-finished:
		close(release)
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		close(release)
		t.Fatal("blocked SQL read serialized cooldown writes")
	}
	if <-result {
		t.Fatal("stale read missed concurrent quarantine")
	}
}

func TestFailoverHealthUnrelatedPublication(t *testing.T) {
	s, c := chatHealthServer(t)
	ctx, now := t.Context(), time.Now()
	var reads atomic.Int32
	if err := s.DB.Callback().Query().After("gorm:query").Register("test:publish", func(db *gorm.DB) {
		if _, ok := db.Statement.Dest.(*[]ChatIsolation); ok && reads.Add(1) == 1 {
			if err := s.CoolChat(ctx, chatScopeKey("billing", "other"), "balance_exhausted", now, now.Add(time.Hour), true); err != nil {
				t.Fatal(err)
			}
		}
	}); err != nil {
		t.Fatal(err)
	}
	if ok, _, err := s.AdmitChat(ctx, c, "M", now, true, time.Minute); !ok || err != nil || reads.Load() != 1 {
		t.Fatalf("unrelated isolation interrupted admission: ok=%v err=%v reads=%d", ok, err, reads.Load())
	}
	if len(s.ChatHealth.publishing) != 0 {
		t.Fatal("completed admission left stale scope watchers")
	}
}

func newHealthBenchmarkServer(b *testing.B) *Server {
	b.Helper()
	db, err := gorm.Open(sqlite.Open(filepath.Join(b.TempDir(), "health.sqlite")))
	if err != nil {
		b.Fatal(err)
	}
	pool, err := db.DB()
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { pool.Close() })
	pool.SetMaxOpenConns(8)
	if err := db.AutoMigrate(&ChatIsolation{}); err != nil {
		b.Fatal(err)
	}
	return &Server{DB: db}
}

func BenchmarkChatHealthAdmission(b *testing.B) {
	s := newHealthBenchmarkServer(b)
	for _, name := range []string{"shared", "independent"} {
		b.Run(name, func(b *testing.B) {
			list := healthCandidates(runtime.GOMAXPROCS(0))
			for i := range list {
				list[i].Binding.Quota = list[i].Key
			}
			var worker atomic.Uint64
			ctx := b.Context()
			b.ReportAllocs()
			b.ResetTimer()
			b.RunParallel(func(pb *testing.PB) {
				c := list[0]
				if name == "independent" {
					c = list[int(worker.Add(1)-1)%len(list)]
				}
				for pb.Next() {
					ok, probe, err := s.AdmitChat(ctx, c, "M", time.Now(), true, time.Minute)
					if err != nil || !ok || probe.id != "" {
						b.Errorf("healthy admission: ok=%v probe=%q err=%v", ok, probe.id, err)
						return
					}
				}
			})
		})
	}
}

func BenchmarkChatHealthPreview(b *testing.B) {
	s := newHealthBenchmarkServer(b)
	for _, n := range []int{10, 50, 100} {
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			list := healthCandidates(n)
			ctx := b.Context()
			b.ReportAllocs()
			b.ResetTimer()
			b.RunParallel(func(pb *testing.PB) {
				list := append([]ChatCandidate(nil), list...)
				for pb.Next() {
					if got, err := s.FilterChatHealth(ctx, list, "M", time.Now()); err != nil || len(got) != n {
						b.Errorf("preview: %d %v", len(got), err)
						return
					}
				}
			})
		})
	}
}
