package models

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"sync/atomic"
	"testing"

	"gorm.io/gorm"
)

func chatLedger(t *testing.T, balance float64) (*gorm.DB, *TokenUsageDB, TokenUsage) {
	t.Helper()
	db := openChatTestDB(t)
	if err := db.AutoMigrate(&User{}); err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&User{ID: "buyer", Username: "buyer", Balance: balance}).Error; err != nil {
		t.Fatal(err)
	}
	store := NewTokenUsageDB(db)
	if store == nil {
		t.Fatal("failed to initialize usage and settlement tables")
	}
	u := TokenUsage{RequestID: "logical", Fingerprint: "attempt-b", ClientID: "direct:b", UserID: "buyer", Model: "chat-model", QuoteRevision: "v1",
		InputTokens: 1000, CachedTokens: 400, OutputTokens: 200, TotalTokens: 1200, IPPM: 2, CIPPM: .5, OPPM: 6, Cost: .0026}
	return db, store, u
}

func assertChatLedger(t *testing.T, db *gorm.DB, rows int64, balance, spent float64) {
	t.Helper()
	for _, table := range []any{&TokenUsage{}, &ChatSettlement{}} {
		var count int64
		if err := db.Model(table).Count(&count).Error; err != nil || count != rows {
			t.Fatalf("%T: count %d, want %d, err %v", table, count, rows, err)
		}
	}
	b, s, err := (&UserDB{db: db}).GetBalance("buyer")
	if err != nil || math.Abs(b-balance) > 1e-12 || math.Abs(s-spent) > 1e-12 {
		t.Fatalf("balance/spent = %v/%v, want %v/%v (%v)", b, s, balance, spent, err)
	}
}

type settleResult struct {
	inserted bool
	err      error
}

func raceChatSettlements(t *testing.T, store *TokenUsageDB, inputs []*TokenUsage) []settleResult {
	t.Helper()
	results := make(chan settleResult, len(inputs))
	start := make(chan struct{})
	for _, u := range inputs {
		go func() {
			<-start
			inserted, err := store.SettleChatOnce(t.Context(), u)
			results <- settleResult{inserted, err}
		}()
	}
	close(start)
	var out []settleResult
	for range inputs {
		out = append(out, <-results)
	}
	return out
}

func TestSettleChatOnce(t *testing.T) {
	db, store, u := chatLedger(t, 1)
	other := u
	other.Fingerprint, other.ClientID, other.Revenue = "attempt-c", "personal-c", u.Cost
	for i, mixed := range []bool{false, true} {
		u.RequestID, other.RequestID = fmt.Sprint(i), fmt.Sprint(i)
		var inputs []*TokenUsage
		for n := range 32 {
			if mixed && n%2 == 0 {
				inputs = append(inputs, &other)
			} else {
				inputs = append(inputs, &u)
			}
		}
		var notifications, conflicts int
		for _, r := range raceChatSettlements(t, store, inputs) {
			switch {
			case r.inserted && r.err == nil:
				notifications++
			case !r.inserted && errors.Is(r.err, ErrChatSettlementConflict):
				conflicts++
			case !r.inserted && r.err == nil:
			default:
				t.Fatalf("unexpected settlement result %+v", r)
			}
		}
		if notifications != 1 || (!mixed && conflicts != 0) || (mixed && conflicts != 16) {
			t.Fatalf("mixed=%t: %d notifications, %d conflicts", mixed, notifications, conflicts)
		}
		var receipt ChatSettlement
		if err := db.Where("logical_request_id = ?", u.RequestID).Take(&receipt).Error; err != nil {
			t.Fatal(err)
		}
		var recorded TokenUsage
		if err := db.Where("request_id = ?", u.RequestID).Take(&recorded).Error; err != nil {
			t.Fatal(err)
		}
		if receipt.WinningAttemptID != recorded.Fingerprint || receipt.BackendID != recorded.ClientID || receipt.Cost != u.Cost || receipt.Revenue != recorded.Revenue ||
			receipt.QuoteRevision != u.QuoteRevision || recorded.UserID != u.UserID || recorded.InputTokens != u.InputTokens || recorded.CachedTokens != u.CachedTokens ||
			recorded.OutputTokens != u.OutputTokens || recorded.Cost != u.Cost || recorded.IPPM != u.IPPM || recorded.CIPPM != u.CIPPM || recorded.OPPM != u.OPPM || recorded.Timestamp.IsZero() {
			t.Fatalf("wrong winner or reserved prices: %+v / %+v", receipt, recorded)
		}
		assertChatLedger(t, db, int64(i+1), 1-float64(i+1)*u.Cost, float64(i+1)*u.Cost)
	}
	// The first receipt belongs to u. Valid but contradictory receipts must fail without changes.
	u.RequestID = "0"
	for _, change := range []func(*TokenUsage){
		func(v *TokenUsage) { v.Fingerprint = "other" }, func(v *TokenUsage) { v.ClientID = "other" },
		func(v *TokenUsage) { v.UserID = "other" }, func(v *TokenUsage) { v.Model = "other" },
		func(v *TokenUsage) { v.QuoteRevision = "v2" }, func(v *TokenUsage) { v.Revenue = .01 },
		func(v *TokenUsage) { v.OPPM += 1; v.Cost += .0002 },
	} {
		v := u
		change(&v)
		if inserted, err := store.SettleChatOnce(t.Context(), &v); inserted || !errors.Is(err, ErrChatSettlementConflict) {
			t.Fatalf("conflicting receipt: %t, %v", inserted, err)
		}
	}
	assertChatLedger(t, db, 2, 1-2*u.Cost, 2*u.Cost)
}

func TestSettleChatOnceFreeAndInvalid(t *testing.T) {
	db, store, u := chatLedger(t, .01)
	if inserted, err := store.SettleChatOnce(t.Context(), nil); inserted || err == nil {
		t.Fatal("accepted missing usage")
	}
	for _, change := range []func(*TokenUsage){
		func(v *TokenUsage) { v.Fingerprint = "" }, func(v *TokenUsage) { v.RequestID = "" }, func(v *TokenUsage) { v.RequestType = "embedding" },
		func(v *TokenUsage) { v.ClientID = "" }, func(v *TokenUsage) { v.InputTokens = -1 }, func(v *TokenUsage) { v.OutputTokens = -1 },
		func(v *TokenUsage) { v.InputTokens, v.CachedTokens, v.OutputTokens, v.TotalTokens = 0, 0, 0, 0 },
		func(v *TokenUsage) { v.TotalTokens++ }, func(v *TokenUsage) { v.CachedTokens = -1 }, func(v *TokenUsage) { v.CachedTokens = v.InputTokens + 1 },
		func(v *TokenUsage) { v.Cost = math.NaN() }, func(v *TokenUsage) { v.Cost = 0 }, func(v *TokenUsage) { v.Cost = -.1 },
		func(v *TokenUsage) { v.Cost = math.Inf(1) }, func(v *TokenUsage) { v.IPPM = math.MaxFloat64 }, func(v *TokenUsage) { v.OPPM = -1 },
		func(v *TokenUsage) { v.CIPPM = math.Inf(1) }, func(v *TokenUsage) { v.Revenue = math.NaN() },
	} {
		v := u
		change(&v)
		if inserted, err := store.SettleChatOnce(t.Context(), &v); inserted || err == nil {
			t.Fatalf("accepted invalid usage: %+v", v)
		}
	}
	assertChatLedger(t, db, 0, .01, 0)
	u.Cost, u.IPPM, u.CIPPM, u.OPPM = 0, 0, 0, 0
	for _, first := range []bool{true, false} {
		if inserted, err := store.SettleChatOnce(t.Context(), &u); inserted != first || err != nil {
			t.Fatalf("free call: %t, %v", inserted, err)
		}
	}
	assertChatLedger(t, db, 1, .01, 0)
	if err := db.Model(&User{}).Where("id = ?", u.UserID).Update("balance", 0).Error; err != nil {
		t.Fatal(err)
	}
	u.RequestID = "free-but-no-balance"
	if inserted, err := store.SettleChatOnce(t.Context(), &u); inserted || err == nil {
		t.Fatal("accepted free call with no eligible balance")
	}
	assertChatLedger(t, db, 1, 0, 0)
}

func TestChatSettlementBalanceRace(t *testing.T) {
	db, store, u := chatLedger(t, .001)
	var inputs []*TokenUsage
	for i := range 8 {
		v := u
		v.RequestID = fmt.Sprint(i)
		inputs = append(inputs, &v)
	}
	winners := 0
	for _, r := range raceChatSettlements(t, store, inputs) {
		if r.inserted && r.err == nil {
			winners++
		} else if r.inserted || r.err == nil || r.err.Error() != "insufficient balance" {
			t.Fatalf("unexpected settlement: inserted=%t err=%v", r.inserted, r.err)
		}
	}
	if winners != 1 {
		t.Fatalf("%d debits, want 1", winners)
	}
	assertChatLedger(t, db, 1, .001-u.Cost, u.Cost)
}

func TestChatSettlementRollback(t *testing.T) {
	db, store, u := chatLedger(t, 1)
	fault := errors.New("injected usage write failure")
	if err := db.Callback().Create().Before("gorm:create").Register("test:fail_chat_usage", func(tx *gorm.DB) {
		if tx.Statement.Table == "token_usages" {
			tx.AddError(fault)
		}
	}); err != nil {
		t.Fatal(err)
	}
	if inserted, err := store.SettleChatOnce(t.Context(), &u); inserted || !errors.Is(err, fault) {
		t.Fatalf("usage failure: %t, %v", inserted, err)
	}
	assertChatLedger(t, db, 0, 1, 0)
	if err := db.Callback().Create().Remove("test:fail_chat_usage"); err != nil {
		t.Fatal(err)
	}
	if inserted, err := store.SettleChatOnce(t.Context(), &u); !inserted || err != nil {
		t.Fatalf("retry after rollback: %t, %v", inserted, err)
	}
	assertChatLedger(t, db, 1, 1-u.Cost, u.Cost)
}

// A connection-pool wrapper injects the fault at the actual COMMIT boundary.
type chatFaultPool struct {
	*sql.DB
	commit func(*sql.Tx) error
}

func (p chatFaultPool) BeginTx(ctx context.Context, opts *sql.TxOptions) (gorm.ConnPool, error) {
	tx, err := p.DB.BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}
	return &chatFaultTx{tx, p.commit}, nil
}

type chatFaultTx struct {
	*sql.Tx
	commit func(*sql.Tx) error
}

func (tx *chatFaultTx) Commit() error { return tx.commit(tx.Tx) }

func TestChatSettlementUnknownCommit(t *testing.T) {
	for _, outcome := range []string{"committed", "rolled-back", "identical-retry-won", "different-winner"} {
		t.Run(outcome, func(t *testing.T) {
			db, store, u := chatLedger(t, 1)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			pool, err := db.DB()
			if err != nil {
				t.Fatal(err)
			}
			lostAck := errors.New("lost commit acknowledgement")
			var otherNotified atomic.Bool
			faultDB := db.WithContext(ctx)
			faultDB.Statement.ConnPool = chatFaultPool{pool, func(tx *sql.Tx) error {
				if outcome == "committed" {
					if err := tx.Commit(); err != nil {
						t.Fatal(err)
					}
				} else {
					if err := tx.Rollback(); err != nil {
						t.Fatal(err)
					}
					if outcome != "rolled-back" {
						retry := u
						if outcome == "different-winner" {
							retry.Fingerprint = "other"
						}
						inserted, err := store.SettleChatOnce(t.Context(), &retry)
						if !inserted || err != nil {
							t.Fatalf("competing retry: %t, %v", inserted, err)
						}
						otherNotified.Store(true)
					}
				}
				cancel()
				return lostAck
			}}
			inserted, err := (&TokenUsageDB{db: faultDB}).SettleChatOnce(ctx, &u)
			switch outcome {
			case "rolled-back":
				if inserted || !errors.Is(err, lostAck) {
					t.Fatalf("unconfirmed write: %t, %v", inserted, err)
				}
				assertChatLedger(t, db, 0, 1, 0)
				return
			case "different-winner":
				if inserted || !errors.Is(err, ErrChatSettlementConflict) {
					t.Fatalf("mismatched commit: %t, %v", inserted, err)
				}
			default:
				if inserted == otherNotified.Load() || err != nil {
					t.Fatalf("readback: %t, %v, other notified %t", inserted, err, otherNotified.Load())
				}
				if again, err := store.SettleChatOnce(t.Context(), &u); again || err != nil {
					t.Fatalf("duplicate after unknown commit: %t, %v", again, err)
				}
			}
			assertChatLedger(t, db, 1, 1-u.Cost, u.Cost)
		})
	}
}
