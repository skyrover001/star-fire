//go:build failover_e2e

package client

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"gorm.io/gorm"
	"star-fire/client/internal/config"
	gwconfig "star-fire/config"
	"star-fire/internal/models"
	"star-fire/pkg/public"
)

// Pause the first inference POST while the test changes the live inventory.
func holdFirst(next chatScript) (chatScript, <-chan struct{}, func()) {
	entered, release := make(chan struct{}), make(chan struct{})
	var first atomic.Bool
	return func(w http.ResponseWriter, r *http.Request, stream bool) {
		if first.CompareAndSwap(false, true) {
			close(entered)
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
		}
		next(w, r, stream)
	}, entered, sync.OnceFunc(func() { close(release) })
}

func awaitInference(t *testing.T, ctx context.Context, entered <-chan struct{}) {
	t.Helper()
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatalf("waiting for upstream inference: %v", ctx.Err())
	}
}

func (f *failoverFixture) updateDirect(id string, change func(*models.DirectBackend)) {
	f.t.Helper()
	var b models.DirectBackend
	if err := f.s.DB.Where("id = ?", id).Take(&b).Error; err != nil {
		f.t.Fatal(err)
	}
	change(&b)
	if err := f.s.DirectBackendDB.Save(&b); err != nil {
		f.t.Fatal(err)
	}
	if err := f.s.LoadDirectBackends(); err != nil {
		f.t.Fatal(err)
	}
}

func TestFailoverE2ECacheCapRollout(t *testing.T) {
	for _, mode := range []string{"off", "shadow", "enforce", "outside"} {
		for _, kind := range []string{"direct", "personal"} {
			t.Run(mode+"/"+kind, func(t *testing.T) {
				f := newFailoverFixture(t)
				gwconfig.Config.ChatFailoverMode = mode
				if mode == "outside" {
					gwconfig.Config.ChatFailoverMode, gwconfig.Config.ChatFailoverPercent = "enforce", 1
				}
				zero, bounded := 0.0, models.CacheCapBounded
				if _, err := f.s.UserPriceCapDB.UpsertWithCacheMode("caller", "M", 3, 8, &zero, &bounded); err != nil {
					t.Fatal(err)
				}
				f.backend(kind, "A", quoteA, chatSuccess)
				for _, path := range []string{"chat/completions", "messages", "responses"} {
					f.post(path, requestBody(path, true), 503)
				}
				f.sequence()
				f.ledger("", 0)
				f.released()
			})
		}
	}
}

func TestFailoverE2EReservedPrice(t *testing.T) {
	const path = "chat/completions"
	for _, kind := range []string{"direct", "personal"} {
		for _, scenario := range []string{"initial", "migration", "off", "shadow", "reselect", "read-error"} {
			t.Run(kind+"/"+scenario, func(t *testing.T) {
				f := newFailoverFixture(t)
				var want []string
				var pauseOn int32 = 2 // health read after the quote has been selected
				if scenario == "migration" {
					f.backend("direct", "A", quoteA, chatHTTPError(503, `{"error":{"code":"server_is_overloaded"}}`, ""))
					pauseOn, want = 4, []string{"A"}
				}
				legacy := scenario == "off" || scenario == "shadow"
				if legacy {
					gwconfig.Config.ChatFailoverMode = scenario
				}
				f.backend(kind, "B", quoteB, chatSuccess)
				q := models.ChatPrice{IPPM: 2.5, OPPM: 6, CIPPM: .25}
				if scenario == "reselect" {
					f.backend("direct", "C", q, chatSuccess)
				}
				var scope string
				if scenario == "initial" {
					scope, _ = (models.ChatCandidate{Binding: binding("B")}).Scope("billing", "M")
					now := time.Now()
					if err := f.s.CoolChat(t.Context(), scope, "balance_exhausted", now, now, true); err != nil {
						t.Fatal(err)
					}
				}
				ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
				defer cancel()
				entered, release := make(chan struct{}), make(chan struct{})
				var health, caps atomic.Int32
				if err := f.s.DB.Callback().Query().After("gorm:query").Register("test:cap-change", func(db *gorm.DB) {
					switch db.Statement.Dest.(type) {
					case *models.UserModelPriceCap:
						n := caps.Add(1)
						if scenario == "read-error" && n == 2 {
							db.AddError(errors.New("cap read failed"))
						}
						if !legacy || n != 1 {
							return
						}
					case *[]models.ChatIsolation:
						if legacy || health.Add(1) != pauseOn {
							return
						}
					default:
						return
					}
					close(entered)
					select {
					case <-release:
					case <-ctx.Done():
					}
				}); err != nil {
					t.Fatal(err)
				}
				done := f.startPost(ctx, f.key, path, requestBody(path, false))
				awaitInference(t, ctx, entered)
				if scenario != "read-error" {
					cap := models.ChatPrice{IPPM: 3, OPPM: 8, CIPPM: .3}
					if scenario == "off" {
						cap.IPPM, cap.CIPPM = 1, 1
					}
					if scenario == "shadow" {
						cap.OPPM, cap.CIPPM = 4, 1
					}
					if _, err := f.s.UserPriceCapDB.Upsert("caller", "M", cap.IPPM, cap.OPPM, cap.CIPPM); err != nil {
						t.Fatal(err)
					}
				}
				close(release)
				got := <-done
				if got.err != nil {
					t.Fatal(got.err)
				}
				if scenario == "reselect" {
					if got.status != 200 {
						t.Fatalf("eligible alternative: %+v", got)
					}
					f.sequence("C")
					f.ledgerAt("direct:C", 1, q)
				} else {
					if got.status != 503 {
						t.Fatalf("over cap or unreadable cap: %+v", got)
					}
					f.sequence(want...)
					f.ledger("", 0)
				}
				if len(f.responseSockets()) != 0 {
					t.Fatal("rejected quote opened a node request")
				}
				if scope != "" {
					var row models.ChatIsolation
					if err := f.s.DB.Where("scope = ?", scope).Take(&row).Error; err != nil || row.Probe != "" || row.ProbeUntil != 0 || row.Failures != 1 {
						t.Fatalf("unused probe not released: %+v, %v", row, err)
					}
				}
				f.released()
			})
		}
	}
}

func TestFailoverE2EMixedDirectCapacity(t *testing.T) {
	const path = "chat/completions"
	for _, first := range []string{"legacy", "enforce"} {
		t.Run(first+"-holds-last-slot", func(t *testing.T) {
			f := newFailoverFixture(t)
			gwconfig.Config.ChatFailoverPercent = 75 // caller hashes to 58, owner to 96
			enforce, legacy := f.key, f.keyFor("owner")
			holder, contender := enforce, legacy
			if first == "legacy" {
				holder, contender = legacy, enforce
			}
			var active, peak atomic.Int32
			script, entered, release := holdFirst(chatSuccess)
			defer release()
			f.backend("direct", "A", quoteA, func(w http.ResponseWriter, r *http.Request, stream bool) {
				n := active.Add(1)
				defer active.Add(-1)
				for old := peak.Load(); old < n && !peak.CompareAndSwap(old, n); old = peak.Load() {
				}
				script(w, r, stream)
			})
			body := requestBody(path, false)
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			done := f.startPost(ctx, holder, path, body)
			awaitInference(t, ctx, entered)
			if err := f.s.LoadDirectBackends(); err != nil {
				t.Fatal(err)
			}
			if views := f.s.DirectBackendViews("M"); len(views) != 1 || views[0].ActiveConns != 1 {
				t.Fatalf("lost in-flight reservation during refresh: %+v", views)
			}
			denied := f.postAs(path, body, contender, 503)
			if first == "legacy" {
				assertPublicError(t, denied, path, "no_available_backend")
			}
			f.sequence("A")
			release()
			got := <-done
			if got.err != nil || got.status != 200 {
				t.Fatalf("slot holder: %+v", got)
			}
			assertAnswer(t, path, false, got.body)
			f.released()
			assertAnswer(t, path, false, f.postAs(path, body, contender, 200))
			f.sequence("A", "A")
			if n := peak.Load(); n != 1 {
				t.Fatalf("peak upstream concurrency = %d, want 1", n)
			}
			// Both callers used their actual cohort's billing path.
			var receipts []models.ChatSettlement
			var usage []models.TokenUsage
			if err := f.s.DB.Find(&receipts).Error; err != nil {
				t.Fatal(err)
			}
			if err := f.s.DB.Find(&usage).Error; err != nil {
				t.Fatal(err)
			}
			if len(receipts) != 1 || receipts[0].UserID != "caller" || len(usage) != 2 || usage[0].UserID == usage[1].UserID {
				t.Fatalf("mixed cohort billing: receipts=%+v usages=%+v", receipts, usage)
			}
			f.released()
		})
	}
}

func TestFailoverE2ERoutingQueries(t *testing.T) {
	for _, mode := range []string{"off", "shadow", "enforce"} {
		for _, count := range []int{10, 100} {
			t.Run(fmt.Sprintf("%s/%d", mode, count), func(t *testing.T) {
				f := newFailoverFixture(t)
				gwconfig.Config.ChatFailoverMode, gwconfig.Config.LBScoreOffline = mode, true
				f.backend("direct", "A", quoteA, chatSuccess)
				for i := range count {
					peer := &models.Client{ID: fmt.Sprint(i), UserID: "owner", ControlConn: &websocket.Conn{}}
					f.s.TrackClient(peer)
					if !f.s.PublishClient(peer, []*public.Model{{Name: "M", IPPM: quoteB.IPPM, OPPM: quoteB.OPPM, CIPPM: quoteB.CIPPM}}, 0, nil) {
						t.Fatal("register candidate")
					}
				}
				var caps, health, members atomic.Int32
				if err := f.s.DB.Callback().Query().After("gorm:query").Register("test:count-routing", func(db *gorm.DB) {
					switch db.Statement.Dest.(type) {
					case *models.UserModelPriceCap:
						caps.Add(1)
					case *[]models.ChatIsolation:
						if n := health.Add(1); n%2 == 0 && n <= 24 {
							now := time.Now()
							if err := f.s.CoolChat(t.Context(), fmt.Sprintf("unrelated-%d", n), "balance_exhausted", now, now.Add(time.Hour), true); err != nil {
								t.Error(err)
							}
						}
					case *models.User, *[]models.User:
						for _, v := range db.Statement.Vars {
							if v == "owner" {
								members.Add(1)
								break
							}
						}
					}
				}); err != nil {
					t.Fatal(err)
				}
				const path = "chat/completions"
				f.post(path, requestBody(path, false), 200)
				f.waitHandlers(1)
				f.sequence("A")
				wantHealth := map[string]int32{"off": 0, "shadow": 1, "enforce": 2}[mode]
				if caps.Load() != 2 || health.Load() != wantHealth || members.Load() != 1 {
					t.Fatalf("routing SQL: members=%d caps=%d health=%d", members.Load(), caps.Load(), health.Load())
				}
			})
		}
	}
}

func TestFailoverE2EMembershipDowngrade(t *testing.T) {
	for _, mode := range []string{"off", "shadow", "enforce"} {
		t.Run(mode, func(t *testing.T) {
			f := newFailoverFixture(t)
			gwconfig.Config.ChatFailoverMode = mode
			f.checkMembershipDowngrade(mode == "enforce")
		})
	}
}

func (f *failoverFixture) checkMembershipDowngrade(receipted bool) {
	t := f.t
	const path = "chat/completions"
	if err := f.s.UserDB.SetContributorMembership("owner", models.MembershipVIP, time.Time{}); err != nil {
		t.Fatal(err)
	}
	f.backend("personal", "A", quoteA, chatSuccess)
	f.backend("direct", "B", quoteB, chatSuccess)
	peer := f.s.GetClientByModel("M", "A")
	limit := 5
	if !f.s.PublishClient(peer, nil, 0, &limit) {
		t.Fatal("raise the node's own capacity before downgrading its owner")
	}
	peer.IncrActiveConnections()
	defer peer.ReleaseConnection()
	// Five more busy nodes from this owner would exhaust the scan budget if
	// the first rejected reservation only refreshed A or excluded its ID.
	for i := range 5 {
		other := &models.Client{ID: fmt.Sprint(i), UserID: "owner", ControlConn: &websocket.Conn{}, ActiveConnections: 1}
		f.s.TrackClient(other)
		if !f.s.PublishClient(other, []*public.Model{{Name: "M", IPPM: 1.5, OPPM: 4, CIPPM: .25}}, 0, &limit) {
			t.Fatal("publish another node for the same contributor")
		}
	}
	var lowered atomic.Bool
	var rechecks atomic.Int32
	if err := f.s.DB.Callback().Query().After("gorm:query").Register("test:downgrade", func(db *gorm.DB) {
		if u, ok := db.Statement.Dest.(*models.User); ok && u.ID == "owner" && lowered.Load() {
			rechecks.Add(1)
		}
		if users, ok := db.Statement.Dest.(*[]models.User); ok && len(*users) == 1 && (*users)[0].ID == "owner" && lowered.CompareAndSwap(false, true) {
			if err := f.s.UserDB.SetContributorMembership("owner", models.MembershipNormal, time.Time{}); err != nil {
				t.Error(err)
			}
		}
	}); err != nil {
		t.Fatal(err)
	}
	assertAnswer(t, path, false, f.post(path, requestBody(path, false), 200))
	f.waitHandlers(1)
	f.sequence("B")
	f.expectLedger("caller", receipted, chatBill{"direct:B", quoteB, 1})
	if rechecks.Load() != 1 || peer.GetActiveConnections() != 1 || len(f.responseSockets()) != 0 {
		t.Fatalf("expected one rejected A reservation and no dispatch, rechecks=%d", rechecks.Load())
	}
}

func TestFailoverE2EEncryptedReservedPrice(t *testing.T) {
	for _, mode := range []string{"off", "shadow", "enforce"} {
		for _, tc := range []struct{ first, backup string }{
			{"responses", ""}, {"openai", ""}, {"responses", "openai"},
		} {
			t.Run(mode+"/"+tc.first+"-to-"+tc.backup, func(t *testing.T) {
				f := newFailoverFixture(t)
				gwconfig.Config.ChatFailoverMode = mode
				f.backend("personal", "A", quoteA, formatSuccess(tc.first), tc.first)
				other := quoteB
				other.CIPPM = .1
				f.backend("direct", "B", other, formatSuccess("responses"), "responses")
				backup := quoteA
				backup.CIPPM = .1
				if tc.backup != "" {
					f.backend("direct", "C", backup, formatSuccess(tc.backup), tc.backup)
				}
				// A fails the second cap check. Only a compatible peer at A's price may take over.
				var reads atomic.Int32
				if err := f.s.DB.Callback().Query().After("gorm:query").Register("test:encrypted-cap", func(db *gorm.DB) {
					if cap, ok := db.Statement.Dest.(*models.UserModelPriceCap); ok && reads.Add(1) > 1 {
						cap.MaxCIPPM = .2
					}
				}); err != nil {
					t.Fatal(err)
				}
				body := fmt.Sprintf(encryptedHistory, false)
				if tc.backup == "" {
					f.post("responses", body, http.StatusServiceUnavailable)
					f.sequence()
					f.expectBills()
				} else {
					assertAnswer(t, "responses", false, f.post("responses", body, http.StatusOK))
					f.sequence("C")
					f.expectLedger("", mode == "enforce", chatBill{"direct:C", backup, 1})
				}
				f.waitHandlers(1)
				if reads.Load() < 2 || len(f.responseSockets()) != 0 {
					t.Fatalf("expected a rejected reservation before dispatch, cap reads=%d", reads.Load())
				}
				f.released()
			})
		}
	}
}

func TestFailoverE2EEncryptedEngine(t *testing.T) {
	for _, mode := range []string{"off", "shadow", "enforce"} {
		for _, tc := range []struct{ other, preferred string }{{"openai", "responses"}, {"anthropic", "openai"}} {
			t.Run(mode+"/"+tc.preferred, func(t *testing.T) {
				f := newFailoverFixture(t)
				gwconfig.Config.ChatFailoverMode = mode
				f.node("node", quoteA, []config.ProxyBackend{
					{Name: "a", Format: tc.other, Enabled: true, BaseURL: f.upstream("A", formatSuccess(tc.other)), APIKey: "fixture"},
					{Name: "b", Format: tc.preferred, Enabled: true, BaseURL: f.upstream("B", formatSuccess(tc.preferred)), APIKey: "fixture"},
					{Name: "c", Format: tc.other, ModelFormats: map[string][]string{"M": {tc.other, tc.preferred}}, Enabled: true, BaseURL: f.upstream("C", formatSuccess(tc.preferred)), APIKey: "fixture"},
				})
				for _, stream := range []bool{false, true} {
					assertAnswer(t, "responses", stream, f.post("responses", fmt.Sprintf(encryptedHistory, stream), 200))
				}
				if picks := f.waitHandlers(2); mode == "shadow" && !slices.Equal(picks, []string{"personal:node/b", "personal:node/c"}) {
					t.Fatalf("shadow did not preview the eligible engine turns: %v", picks)
				}
				f.sequence("B", "C")
				f.expectLedger("", mode == "enforce", chatBill{"node", quoteA, 2})
				f.released()
			})
		}
	}
}

func TestFailoverE2EEngineAffinity(t *testing.T) {
	const path = "chat/completions"
	f := newFailoverFixture(t)
	f.s.Affinity = models.NewMemoryAffinityStore(time.Hour, time.Minute, 100)
	t.Cleanup(f.s.Affinity.Close)
	var calls atomic.Int32
	f.node("node", quoteA, []config.ProxyBackend{
		{Name: "a", Format: "openai", Enabled: true, BaseURL: f.upstream("A", func(w http.ResponseWriter, r *http.Request, stream bool) {
			if calls.Add(1) == 5 {
				chatHTTPError(503, `{"error":{"code":"server_is_overloaded"}}`, "")(w, r, stream)
				return
			}
			chatSuccess(w, r, stream)
		}), APIKey: "fixture-a"},
		{Name: "b", Format: "openai", Enabled: true, BaseURL: f.upstream("B", chatSuccess), APIKey: "fixture-b"},
	})
	body := requestBody(path, false)
	other := strings.Replace(body, "hello", "different session", 1)
	for i, req := range []string{body, body, body, body, other, body, body} {
		assertAnswer(t, path, false, f.post(path, req, 200))
		f.waitHandlers(i + 1)
	}
	f.sequence("A", "A", "A", "A", "B", "A", "B", "B")
	f.ledgerAt("node", 7, quoteA)
	f.released()
}

func TestFailoverE2EOffShadow(t *testing.T) {
	const path = "chat/completions"
	body := requestBody(path, false)
	const payError = `{"error":{"code":"insufficient_balance"}}`
	var baseline []string
	for _, mode := range []string{"off", "shadow"} {
		t.Run(mode, func(t *testing.T) {
			f := newFailoverFixture(t)
			gwconfig.Config.ChatFailoverMode = mode
			var calls atomic.Int32
			a := f.backend("direct", "A", quoteA, func(w http.ResponseWriter, r *http.Request, stream bool) {
				switch calls.Add(1) {
				case 1:
					chatSuccess(w, r, stream)
				case 2:
					chatHTTPError(402, payError, "")(w, r, stream)
				default:
					chatHTTPError(503, `{"error":{"code":"server_is_overloaded"}}`, "")(w, r, stream)
				}
			})
			b := f.backend("direct", "B", quoteB, chatSuccess)
			answers := []string{f.post(path, body, 200), f.post(path, body, 402), f.post(path, requestBody(path, true), 200)}
			assertAnswer(t, path, false, answers[0])
			assertAnswer(t, path, true, answers[2])
			if answers[1] != payError {
				t.Fatalf("legacy 4xx was not passed through: %s", answers[1])
			}
			pick := ""
			if mode == "shadow" {
				pick = a
				if baseline != nil && !slices.Equal(answers, baseline) {
					t.Fatalf("shadow changed the legacy responses: %q vs %q", answers, baseline)
				}
			} else {
				baseline = answers
			}
			if picks := f.waitHandlers(3); !slices.Equal(picks, []string{pick, pick, pick}) {
				t.Fatalf("unexpected shadow predictions: %q", picks)
			}
			f.sequence("A", "A", "A", "B")
			f.expectLedger("caller", false, chatBill{a, quoteA, 1}, chatBill{b, quoteB, 1})
			var count int64
			if err := f.s.DB.Model(&models.ChatIsolation{}).Count(&count).Error; err != nil || count != 0 {
				t.Fatalf("legacy requests wrote inference isolation: %d, %v", count, err)
			}
			f.released()
		})
	}
	t.Run("mixed-cohorts-discovery-and-control-success", func(t *testing.T) {
		f := newFailoverFixture(t)
		gwconfig.Config.ChatFailoverPercent = 75 // caller=58 (enforce); owner=96 (legacy)
		control := f.keyFor("owner")
		var first atomic.Bool
		a := f.backend("personal", "A", quoteA, func(w http.ResponseWriter, r *http.Request, stream bool) {
			if first.CompareAndSwap(false, true) {
				chatHTTPError(402, payError, "")(w, r, stream)
				return
			}
			chatSuccess(w, r, stream)
		})
		b := f.backend("direct", "B", quoteB, chatSuccess)
		answer := func(key string, completed int) {
			assertAnswer(t, path, false, f.postAs(path, body, key, 200))
			f.waitHandlers(completed)
		}
		answer(f.key, 1)
		f.sequence("A", "B")
		var isolation models.ChatIsolation
		if err := f.s.DB.Take(&isolation).Error; err != nil || isolation.Reason != "balance_exhausted" {
			t.Fatalf("missing initial billing isolation: %+v, %v", isolation, err)
		}
		answer(control, 2)
		f.sequence("A", "B", "A") // The legacy cohort does not consult enforce isolation.
		n := f.nodes[0]
		reads := f.modelReads.Load()
		if _, err := n.discoverModels(t.Context()); err != nil || f.modelReads.Load() != reads+1 {
			t.Fatalf("expected one successful upstream /models discovery: %d -> %d, %v", reads, f.modelReads.Load(), err)
		}
		// A cheaper refreshed quote is observable at the gateway and still must not admit A.
		n.SetModelPrice("openai", .9, quoteA.OPPM, quoteA.CIPPM, "M")
		n.pushModelUpdate()
		waitForInventory(t, "refreshed A inventory", func() bool { return f.peers[0].ModelSnapshot("M").IPPM == .9 })
		answer(f.key, 3)
		f.sequence("A", "B", "A", "B")
		var rows []models.ChatIsolation
		if err := f.s.DB.Find(&rows).Error; err != nil || len(rows) != 1 || rows[0] != isolation {
			t.Fatalf("control success or discovery changed enforce isolation: %+v, %v", rows, err)
		}
		f.expectLedger("caller", true, chatBill{b, quoteB, 2})
		f.expectLedger("owner", false, chatBill{a, quoteA, 1})
		f.released()
	})
}

func TestFailoverE2EPriceAndMode(t *testing.T) {
	const path = "chat/completions"
	for _, reprice := range []bool{false, true} {
		name := map[bool]string{false: "affinity-above-cheapest-layer", true: "affinity-in-repriced-layer"}[reprice]
		t.Run(name, func(t *testing.T) {
			f := newFailoverFixture(t)
			f.s.Affinity = models.NewMemoryAffinityStore(time.Hour, time.Minute, 100)
			t.Cleanup(f.s.Affinity.Close)
			gwconfig.Config.LBScoreOffline, gwconfig.Config.LBWeightService = true, 1
			c := f.backend("personal", "C", quoteB, chatSuccess)
			f.peers[0].SetCachedScores(1, 0) // An equal-price Direct wins on quality unless C has affinity.
			body := requestBody(path, false)
			assertAnswer(t, path, false, f.post(path, body, 200))
			f.waitHandlers(1)
			if f.s.Affinity.Len() != 1 {
				t.Fatal("warm-up did not establish affinity with C")
			}

			a, entered, release := holdFirst(chatHTTPError(503, `{"error":{"code":"server_is_overloaded"}}`, ""))
			defer release()
			f.backend("direct", "A", quoteA, a)
			b := f.backend("direct", "B", quoteA, chatSuccess)
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			done := f.startPost(ctx, f.key, path, body)
			awaitInference(t, ctx, entered)
			if reprice {
				f.updateDirect("B", func(b *models.DirectBackend) {
					m := b.Models[0]
					m.IPPM, m.OPPM, m.CIPPM = quoteB.IPPM, quoteB.OPPM, quoteB.CIPPM
				})
			}
			release()
			got := <-done
			if got.err != nil || got.status != 200 {
				t.Fatalf("request after warm-up: %+v", got)
			}
			assertAnswer(t, path, false, got.body)
			f.waitHandlers(2)
			if f.s.Affinity.Stats().Hits == 0 {
				t.Fatal("the second request did not find the warm-up conversation")
			}
			if reprice {
				f.sequence("C", "A", "C")
				f.ledgerAt(c, 2, quoteB)
			} else {
				f.sequence("C", "A", "B")
				f.expectBills(chatBill{c, quoteB, 1}, chatBill{b, quoteA, 1})
			}
			f.released()
		})
	}
	for _, tc := range []struct {
		name, routing string
		direct        bool
		score         float64
		status        int
		calls         []string
	}{
		{"stability-direct-first", "stability", true, .25, 200, []string{"A", "B"}},
		{"balanced-score-floor", "balanced", true, .25, 503, []string{"A"}},
		{"balanced-direct-off", "balanced", false, .75, 200, []string{"B"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFailoverFixture(t)
			gwconfig.Config.LBScoreOffline, gwconfig.Config.LBWeightStability, gwconfig.Config.LBBalancedMinScore = true, 1, .5
			f.backend("direct", "A", quoteB, chatHTTPError(503, `{"error":{"code":"server_is_overloaded"}}`, ""))
			gwconfig.Config.DirectBackendsEnabled = tc.direct
			b := f.backend("personal", "B", quoteA, chatSuccess)
			f.peers[0].SetCachedScores(tc.score, 1)
			body := strings.TrimSuffix(requestBody(path, false), "}") + `,"routing":"` + tc.routing + `"}`
			got := f.post(path, body, tc.status)
			if tc.status == 200 {
				assertAnswer(t, path, false, got)
				f.ledgerAt(b, 1, quoteA)
			} else {
				assertPublicError(t, got, path, "no_available_backend")
				f.ledger("", 0)
			}
			f.sequence(tc.calls...)
			f.released()
		})
	}
	for _, change := range []string{"rerank", "above-cache-cap", "new-endpoint", "new-credential", "reserved-winner"} {
		t.Run(change, func(t *testing.T) {
			f := newFailoverFixture(t)
			next := chatHTTPError(503, `{"error":{"code":"server_is_overloaded"}}`, "")
			if change == "reserved-winner" {
				next = chatSuccess
			}
			script, entered, release := holdFirst(next)
			defer release()
			f.backend("direct", "A", quoteA, script)
			f.backend("direct", "B", quoteB, chatSuccess)
			if change == "rerank" {
				f.backend("direct", "C", models.ChatPrice{IPPM: 2.5, OPPM: 6, CIPPM: .5}, chatSuccess)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			done := f.startPost(ctx, f.key, path, requestBody(path, false))
			awaitInference(t, ctx, entered)
			id := "B"
			if change == "reserved-winner" {
				id = "A"
			}
			f.updateDirect(id, func(b *models.DirectBackend) {
				switch change {
				case "rerank", "reserved-winner":
					b.Models[0].IPPM = 3
				case "above-cache-cap":
					b.Models[0].CIPPM = 1.01
				case "new-endpoint":
					b.BaseURL = f.upstream("replacement", chatSuccess) + "/v1"
				case "new-credential":
					b.APIKey = "fixture-replacement"
				}
			})
			release()
			got := <-done
			if got.err != nil {
				t.Fatal(got.err)
			}
			switch change {
			case "rerank", "reserved-winner":
				if got.status != 200 {
					t.Fatalf("status=%d body=%s", got.status, got.body)
				}
				assertAnswer(t, path, false, got.body)
				if change == "rerank" {
					f.sequence("A", "C")
					f.ledgerAt("direct:C", 1, models.ChatPrice{IPPM: 2.5, OPPM: 6, CIPPM: .5})
				} else {
					f.sequence("A")
					f.ledgerAt("direct:A", 1, quoteA)
				}
			default:
				if got.status != 503 {
					t.Fatalf("status=%d body=%s", got.status, got.body)
				}
				assertPublicError(t, got.body, path, "no_available_backend")
				f.sequence("A")
				f.ledger("", 0)
			}
			f.released()
		})
	}
}

func TestFailoverE2EIngress(t *testing.T) {
	for _, path := range []string{"chat/completions", "messages", "responses"} {
		t.Run(path, func(t *testing.T) {
			f := newFailoverFixture(t)
			f.backend("personal", "A", quoteA, chatHTTPError(401, `{"error":{"code":"invalid_api_key","message":"fixture-private"}}`, ""))
			winner := f.backend("direct", "B", quoteB, chatSuccess)
			body := requestBody(path, false)
			f.postAs(path, body, "fixture-invalid", 401)
			if err := f.s.DB.Model(&models.User{}).Where("id = ?", "owner").Update("balance", 0).Error; err != nil {
				t.Fatal(err)
			}

			f.postAs(path, body, f.keyFor("owner"), 402)
			f.post(path, "{", 400)
			f.post(path, strings.Replace(body, `"M"`, `"missing"`, 1), 404)
			f.sequence()
			f.ledger("", 0)
			gwconfig.Config.RateLimitNormal, gwconfig.Config.RateLimitEnabled = "2:0", true
			assertAnswer(t, path, false, f.post(path, body, 200)) // A -> B uses one RPM
			assertAnswer(t, path, false, f.post(path, body, 200))
			assertPublicError(t, f.post(path, body, 429), path, "rate_limit_exceeded")
			f.sequence("A", "B", "B")
			f.ledger(winner, 2)
			f.released()
		})
	}
}

func TestFailoverE2EQuotaReset(t *testing.T) {
	const path = "chat/completions"
	const quotaError = `{"error":{"code":"Throttling","type":"rate_limit","message":"week allocated quota exceeded"}}`
	body := requestBody(path, false)
	sharePool := func(a, b string) {
		bindings := gwconfig.Config.ChatFailoverBindings
		for _, key := range []string{a, b} {
			binding := bindings[key]
			binding.Provider, binding.Quota = "coding_plan", "shared-plan"
			bindings[key] = binding
		}
	}
	t.Run("persistent-pool-single-probe", func(t *testing.T) {
		f := newFailoverFixtureAt(t, "gateway.sqlite")
		reset := time.Now().UTC().Truncate(time.Second).Add(time.Hour)
		probe, entered, release := holdFirst(chatSuccess)
		defer release()
		var first atomic.Bool
		a := f.backend("direct", "A", quoteA, func(w http.ResponseWriter, r *http.Request, stream bool) {
			if first.CompareAndSwap(false, true) {
				chatHTTPError(429, quotaError, reset.Format(http.TimeFormat))(w, r, stream)
				return
			}
			probe(w, r, stream)
		})
		b := f.backend("direct", "B", models.ChatPrice{IPPM: 1.5, OPPM: 5, CIPPM: .25}, chatSuccess)
		c := f.backend("direct", "C", quoteB, chatSuccess)
		sharePool(a, b)
		answer := func() { assertAnswer(t, path, false, f.post(path, body, 200)) }
		answer()
		f.sequence("A", "C")
		f.released()
		f.closeGateway()
		f.openGateway() // Fresh router, health store and SQL connection, same file and API key.
		answer()
		f.sequence("A", "C", "C")
		var rows []models.ChatIsolation
		if err := f.s.DB.Find(&rows).Error; err != nil || len(rows) != 1 || rows[0].Reason != "quota_exhausted" || rows[0].Until != reset.UnixMilli() {
			t.Fatalf("persisted quota deadline: %+v, %v", rows, err)
		}
		// Advance just the persisted recovery point, leaving the revision and lease intact.
		if err := f.s.DB.Model(&rows[0]).Update("until", time.Now().Add(-time.Millisecond).UnixMilli()).Error; err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		done := f.startPost(ctx, f.key, path, body)
		awaitInference(t, ctx, entered)
		answer() // A is occupied, B is idle but shares the active quota probe.
		f.sequence("A", "C", "C", "A", "C")
		release()
		got := <-done
		if got.err != nil || got.status != 200 {
			t.Fatalf("recovery probe: %+v", got)
		}
		assertAnswer(t, path, false, got.body)
		answer()
		f.sequence("A", "C", "C", "A", "C", "A")
		var count int64
		if err := f.s.DB.Model(&models.ChatIsolation{}).Count(&count).Error; err != nil || count != 0 {
			t.Fatalf("after successful inference: isolations=%d err=%v", count, err)
		}
		f.expectBills(chatBill{a, quoteA, 2}, chatBill{c, quoteB, 3})
		f.released()
	})
	t.Run("inconclusive-probe-keeps-pool-cooling", func(t *testing.T) {
		f := newFailoverFixture(t)
		var first atomic.Bool
		a := f.backend("direct", "A", quoteA, func(w http.ResponseWriter, r *http.Request, stream bool) {
			if first.CompareAndSwap(false, true) {
				chatHTTPError(429, quotaError, "0")(w, r, stream)
				return
			}
			chatHTTPError(503, `{"error":{"code":"server_is_overloaded"}}`, "")(w, r, stream)
		})
		b := f.backend("direct", "B", models.ChatPrice{IPPM: 1.5, OPPM: 5, CIPPM: .25}, chatSuccess)
		c := f.backend("direct", "C", quoteB, chatSuccess)
		sharePool(a, b)
		start := time.Now()
		for range 3 {
			assertAnswer(t, path, false, f.post(path, body, 200))
		}
		f.sequence("A", "C", "A", "C", "C")
		var row models.ChatIsolation
		if err := f.s.DB.Take(&row).Error; err != nil || row.Reason != "quota_exhausted" || row.Failures != 2 || row.Probe != "" || row.Until < start.Add(30*time.Minute).UnixMilli() || row.Until > time.Now().Add(30*time.Minute).UnixMilli() {
			t.Fatalf("next shared-pool recovery: %+v, %v", row, err)
		}
		f.ledger(c, 3)
		f.released()
	})
	for _, tc := range []struct {
		name, envelope string
		strong         bool
	}{
		{"confirmed-without-reset", `{"error":{"code":"Throttling","type":"rate_limit","message":"month allocated quota exceeded"}}`, true},
		{"ambiguous-quota", `{"error":{"type":"rate_limit","message":"usage allocated quota exceeded"}}`, false},
		{"contradictory-explicit-type", `{"error":{"type":"credit_balance_exhausted","message":"week allocated quota exceeded"}}`, false},
		{"contradictory-explicit-code", `{"error":{"code":"credit_balance_exhausted","message":"week allocated quota exceeded"}}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFailoverFixture(t)
			f.backend("personal", "A", quoteA, chatHTTPError(429, tc.envelope, ""))
			b := f.backend("direct", "B", quoteB, chatSuccess)
			sharePool("personal:A/proxy", b)
			start := time.Now()
			if tc.strong {
				assertPublicError(t, f.post(path, body, 503), path, "no_available_backend")
				var row models.ChatIsolation
				if err := f.s.DB.Take(&row).Error; err != nil || row.Reason != "quota_exhausted" || row.Until < start.Add(15*time.Minute).UnixMilli() || row.Until > time.Now().Add(15*time.Minute).UnixMilli() {
					t.Fatalf("first controlled probe deadline: %+v, %v", row, err)
				}
				f.sequence("A")
				f.ledger("", 0)
			} else {
				assertAnswer(t, path, false, f.post(path, body, 200))
				var count int64
				if err := f.s.DB.Model(&models.ChatIsolation{}).Count(&count).Error; err != nil || count != 0 {
					t.Fatalf("ambiguous quota created durable isolation: %d, %v", count, err)
				}
				f.sequence("A", "B")
				f.ledger(b, 1)
			}
			f.released()
		})
	}
}
