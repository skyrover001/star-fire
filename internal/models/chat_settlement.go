package models

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// ChatSettlement is the receipt for one logical chat request. Historical usage
// rows and embeddings retain their original, non-unique request IDs.
type ChatSettlement struct {
	LogicalRequestID string `gorm:"size:191;primaryKey;not null"`
	WinningAttemptID string `gorm:"not null"`
	BackendID        string `gorm:"not null"`
	UserID           string `gorm:"not null"`
	Model            string `gorm:"not null"`
	QuoteRevision    string
	Cost             float64   `gorm:"not null"`
	Revenue          float64   `gorm:"not null"`
	SettledAt        time.Time `gorm:"autoCreateTime;not null"`
	WriteID          string    `gorm:"size:36;not null" json:"-"` // distinguishes identical writers after an ambiguous commit
}

var ErrChatSettlementConflict = errors.New("chat settlement conflicts with the recorded winner or amount")

func (s ChatSettlement) verify(db *gorm.DB) (ours bool, err error) {
	var stored ChatSettlement
	if err := db.Where("logical_request_id = ?", s.LogicalRequestID).Take(&stored).Error; err != nil {
		return false, err
	}
	if s.LogicalRequestID != stored.LogicalRequestID || s.WinningAttemptID != stored.WinningAttemptID ||
		s.UserID != stored.UserID || s.BackendID != stored.BackendID || s.Model != stored.Model ||
		s.QuoteRevision != stored.QuoteRevision || s.Cost != stored.Cost || s.Revenue != stored.Revenue {
		return false, ErrChatSettlementConflict
	}
	return stored.WriteID == s.WriteID, nil
}

func validateChatUsage(u *TokenUsage) error {
	if u == nil || strings.TrimSpace(u.RequestID) == "" || strings.TrimSpace(u.Fingerprint) == "" ||
		strings.TrimSpace(u.UserID) == "" || strings.TrimSpace(u.ClientID) == "" || strings.TrimSpace(u.Model) == "" {
		return errors.New("chat settlement requires a logical request, winning attempt, user, backend and model")
	}
	if u.RequestType != "" && u.RequestType != "chat" {
		return errors.New("chat settlement requires chat usage")
	}
	if u.TotalTokens <= 0 || u.InputTokens < 0 || u.OutputTokens < 0 || u.InputTokens != u.TotalTokens-u.OutputTokens ||
		u.CachedTokens < 0 || u.CachedTokens > u.InputTokens {
		return errors.New("invalid chat token counts")
	}
	quote := ChatPrice{u.IPPM, u.OPPM, u.CIPPM}
	if !quote.valid() || !finiteNonnegative(u.Cost) || !finiteNonnegative(u.Revenue) {
		return errors.New("invalid chat quote or amount")
	}
	want := (float64(u.InputTokens-u.CachedTokens)*u.IPPM + float64(u.CachedTokens)*u.CIPPM + float64(u.OutputTokens)*u.OPPM) / 1e6
	// Allow rounding from a different summation order, but never turn a
	// nonzero charge into a free call (including very small amounts).
	if !finiteNonnegative(want) || math.Abs(u.Cost-want) > 1e-15*want {
		return errors.New("chat cost does not match token counts and reserved prices")
	}
	return nil
}

// SettleChatOnce commits the winning receipt, balance change and usage row
// together. Only the caller receiving (true, nil) may send an income notice.
func (tdb *TokenUsageDB) SettleChatOnce(ctx context.Context, usage *TokenUsage) (inserted bool, err error) {
	if err := validateChatUsage(usage); err != nil {
		return false, err
	}
	if tdb == nil || tdb.db == nil || ctx == nil {
		return false, errors.New("chat settlement requires a database and context")
	}
	u := *usage // GORM fills IDs and timestamps. Callers may retry the same input concurrently.
	u.ID = 0
	if u.Timestamp.IsZero() {
		u.Timestamp = tdb.db.NowFunc()
	}
	receipt := ChatSettlement{
		LogicalRequestID: u.RequestID, WinningAttemptID: u.Fingerprint, UserID: u.UserID, BackendID: u.ClientID,
		Model: u.Model, QuoteRevision: u.QuoteRevision, Cost: u.Cost, Revenue: u.Revenue, WriteID: uuid.NewString(),
	}
	var readyToCommit bool
	err = tdb.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&receipt).Error; err != nil {
			return err
		}
		// MySQL with clientFoundRows can report 1 for both a new insert and
		// a no-op duplicate. The stored write ID is unambiguous on both drivers.
		// Use a locking (current) read inside the transaction. Taking a
		// repeatable-read snapshot here can stale the subsequent balance check.
		ours, err := receipt.verify(tx.Clauses(clause.Locking{Strength: "UPDATE"}))
		if err != nil {
			return err
		}
		if ours {
			if err := recordChatCharge(tx, &u); err != nil {
				return err
			}
		}
		inserted = ours
		readyToCommit = true
		return nil
	})
	if err == nil {
		return inserted, nil
	}
	if !readyToCommit {
		return false, err
	}

	// COMMIT may have succeeded even if the connection or deadline was lost.
	// Read from the writer using the original logical ID and a bounded context.
	checkCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	ours, checkErr := receipt.verify(tdb.db.WithContext(checkCtx))
	if checkErr != nil {
		return false, errors.Join(err, fmt.Errorf("verify chat commit: %w", checkErr))
	}
	return ours, nil
}

func recordChatCharge(tx *gorm.DB, u *TokenUsage) error {
	if u.Cost == 0 {
		// A zero-price call still needs an eligible account. A no-op UPDATE
		// may affect zero rows on MySQL, so lock the eligible row directly.
		err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Select("id").
			Where("id = ? AND balance > 0", u.UserID).Take(&User{}).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return errors.New("insufficient balance")
		}
		if err != nil {
			return err
		}
	} else if err := (&UserDB{db: tx}).DeductBalance(u.UserID, u.Cost); err != nil {
		return err
	}
	return tx.Create(u).Error
}
