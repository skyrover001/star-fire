package models

import (
	"context"
	"errors"
	"fmt"
	"log"
	"math"
	"math/rand/v2"
	"net/url"
	"sync"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type ChatPrice struct{ IPPM, OPPM, CIPPM float64 }

func finiteNonnegative(v float64) bool { return v >= 0 && v <= math.MaxFloat64 }

func (p ChatPrice) valid() bool {
	return finiteNonnegative(p.IPPM) && finiteNonnegative(p.OPPM) && finiteNonnegative(p.CIPPM)
}

// Allows compares all three prices against their inclusive ceilings.
func (p ChatPrice) Allows(quote ChatPrice) bool {
	return quote.valid() && quote.IPPM <= p.IPPM && quote.OPPM <= p.OPPM && quote.CIPPM <= p.CIPPM
}

type CacheCapMode string

const (
	CacheCapBounded   CacheCapMode = "bounded"
	CacheCapUnlimited CacheCapMode = "unlimited"
)

var ErrInvalidPriceCap = errors.New("invalid price cap")

// UserModelPriceCap stores per-user, per-model price cap configuration.
// Unique constraint: (UserID, Model).
type UserModelPriceCap struct {
	ID           string        `gorm:"primaryKey" json:"id"`
	UserID       string        `gorm:"uniqueIndex:idx_user_model;not null" json:"user_id"`
	Model        string        `gorm:"uniqueIndex:idx_user_model;not null" json:"model"`
	MaxIPPM      float64       `gorm:"column:max_ip_pm;not null" json:"max_ippm"`              // max input price per million tokens
	MaxOPPM      float64       `gorm:"not null" json:"max_oppm"`                               // max output price per million tokens
	MaxCIPPM     float64       `gorm:"column:max_c_ip_pm;not null;default:0" json:"max_cippm"` // max cached input price per million tokens
	CacheCapMode *CacheCapMode `gorm:"size:16" json:"cache_cap_mode"`                          // NULL preserves legacy zero ambiguity
	CreatedAt    time.Time     `json:"created_at"`
	UpdatedAt    time.Time     `json:"updated_at"`
}

// priceCapCacheEntry is an in-memory TTL cache entry.
type priceCapCacheEntry struct {
	maxIPPM   float64
	maxOPPM   float64
	maxCIPPM  float64
	expiresAt time.Time
}

const priceCapCacheTTL = 60 * time.Second

// UserPriceCapDB persists price caps and caches reads for legacy callers.
type UserPriceCapDB struct {
	db      *gorm.DB
	cache   sync.Map     // legacy reader only
	cacheMu sync.RWMutex // serialize invalidation with in-flight cache fills
}

func NewUserPriceCapDB(db *gorm.DB) *UserPriceCapDB {
	if err := db.AutoMigrate(&UserModelPriceCap{}); err != nil {
		log.Fatalf("migrate UserModelPriceCap failed: %v", err)
	}
	return &UserPriceCapDB{db: db}
}

func priceCapCacheKey(userID, model string) string {
	return url.QueryEscape(userID) + ":" + model
}

// ChatPriceCap reads the current committed cap. A legacy zero requires user
// confirmation before enforcement. Only an absent row means all prices are unlimited.
func (p *UserPriceCapDB) ChatPriceCap(userID, model string) (ChatPrice, bool, error) {
	return p.ChatPriceCapContext(context.Background(), userID, model)
}

func (p *UserPriceCapDB) ChatPriceCapContext(ctx context.Context, userID, model string) (cap ChatPrice, ambiguous bool, err error) {
	if p == nil || p.db == nil {
		return ChatPrice{}, false, errors.New("price cap database unavailable")
	}
	var row UserModelPriceCap
	result := p.db.WithContext(ctx).Select("max_ip_pm", "max_oppm", "max_c_ip_pm", "cache_cap_mode").Where("user_id = ? AND model = ?", userID, model).Limit(1).Find(&row)
	if result.Error != nil {
		return ChatPrice{}, false, result.Error
	}
	if result.RowsAffected == 0 {
		return ChatPrice{math.MaxFloat64, math.MaxFloat64, math.MaxFloat64}, false, nil
	}
	cap = ChatPrice{row.MaxIPPM, row.MaxOPPM, row.MaxCIPPM}
	if !cap.valid() {
		return ChatPrice{}, false, fmt.Errorf("%w: invalid stored ceiling", ErrInvalidPriceCap)
	}
	if row.CacheCapMode == nil {
		return cap, cap.CIPPM == 0, nil
	}
	switch *row.CacheCapMode {
	case CacheCapUnlimited:
		cap.CIPPM = math.MaxFloat64
	case CacheCapBounded:
	default:
		return ChatPrice{}, false, fmt.Errorf("%w: unknown stored cache mode", ErrInvalidPriceCap)
	}
	return cap, false, nil
}

func (p ChatPrice) Tighten(now ChatPrice) ChatPrice {
	return ChatPrice{min(p.IPPM, now.IPPM), min(p.OPPM, now.OPPM), min(p.CIPPM, now.CIPPM)}
}

// CheckReservedPrice is the price decision point. The exact slot and quote are
// held, but no registry lock or DB transaction spans this read or inference.
func (p *ChatSelection) CheckReservedPrice(ctx context.Context, s *Server, quote ChatPrice, legacy bool) (bool, error) {
	if legacy && p.UserID == "" {
		return p.Cap.Allows(quote), nil
	}
	cap, ambiguous, err := s.UserPriceCapDB.ChatPriceCapContext(ctx, p.UserID, p.Model)
	if err != nil {
		return false, err
	}
	if ambiguous {
		if !legacy {
			return false, ErrInvalidPriceCap
		}
		cap.CIPPM = math.MaxFloat64
	}
	p.Cap = p.Cap.Tighten(cap)
	return p.Cap.Allows(quote), nil
}

// NewChatSelection reads the entrance ceiling once for both shadow and live routing.
func (s *Server) NewChatSelection(ctx context.Context, model, userID string) (ChatSelection, error) {
	p := ChatSelection{Model: model, UserID: userID, metrics: &chatMetrics{ctx: ctx}, Cap: ChatPrice{math.MaxFloat64, math.MaxFloat64, math.MaxFloat64}}
	if userID == "" {
		return p, nil
	}
	cap, ambiguous, err := s.UserPriceCapDB.ChatPriceCapContext(ctx, userID, model)
	if err != nil {
		return ChatSelection{}, err
	}
	if ambiguous {
		cap.CIPPM = math.MaxFloat64
	}
	p.Cap, p.Ambiguous = cap, ambiguous
	return p, nil
}

// Compatibility for callers outside the HTTP chat handlers.
func (s *Server) cachedSelection(model, userID string) ChatSelection {
	p := ChatSelection{Model: model, UserID: userID, metrics: new(chatMetrics), Cap: ChatPrice{math.MaxFloat64, math.MaxFloat64, math.MaxFloat64}}
	if s.UserPriceCapDB != nil && userID != "" {
		p.Cap.IPPM, p.Cap.OPPM, p.Cap.CIPPM = s.UserPriceCapDB.GetPriceCap(userID, model)
	}
	return p
}

// GetPriceCap returns the configured price caps for a user+model pair.
// Returns math.MaxFloat64 for all if no cap is configured (= unlimited).
func (p *UserPriceCapDB) GetPriceCap(userID, model string) (maxIPPM, maxOPPM, maxCIPPM float64) {
	key := priceCapCacheKey(userID, model)
	p.cacheMu.RLock()
	defer p.cacheMu.RUnlock()

	if v, ok := p.cache.Load(key); ok {
		entry := v.(*priceCapCacheEntry)
		if time.Now().Before(entry.expiresAt) {
			return entry.maxIPPM, entry.maxOPPM, entry.maxCIPPM
		}
		p.cache.Delete(key)
	}

	cap, ambiguous, err := p.ChatPriceCap(userID, model)
	if err != nil {
		log.Printf("GetPriceCap query error: %v", err)
		return math.MaxFloat64, math.MaxFloat64, math.MaxFloat64
	}
	if ambiguous {
		cap.CIPPM = math.MaxFloat64
	}
	p.setCache(key, cap.IPPM, cap.OPPM, cap.CIPPM)
	return cap.IPPM, cap.OPPM, cap.CIPPM
}

func (p *UserPriceCapDB) setCache(key string, maxIPPM, maxOPPM, maxCIPPM float64) {
	p.cache.Store(key, &priceCapCacheEntry{
		maxIPPM:   maxIPPM,
		maxOPPM:   maxOPPM,
		maxCIPPM:  maxCIPPM,
		expiresAt: time.Now().Add(priceCapCacheTTL),
	})
}

// Upsert retains the legacy convention where zero did not express a cache mode.
func (p *UserPriceCapDB) Upsert(userID, model string, maxIPPM, maxOPPM, maxCIPPM float64) (*UserModelPriceCap, error) {
	return p.UpsertWithCacheMode(userID, model, maxIPPM, maxOPPM, &maxCIPPM, nil)
}

func (p *UserPriceCapDB) UpsertWithCacheMode(userID, model string, maxIPPM, maxOPPM float64, maxCIPPM *float64, mode *CacheCapMode) (*UserModelPriceCap, error) {
	row := UserModelPriceCap{ID: uuid.NewString(), UserID: userID, Model: model, MaxIPPM: maxIPPM, MaxOPPM: maxOPPM, CacheCapMode: mode}
	if maxCIPPM != nil {
		row.MaxCIPPM = *maxCIPPM
	}
	if !(ChatPrice{maxIPPM, maxOPPM, row.MaxCIPPM}).valid() {
		return nil, fmt.Errorf("%w: ceilings must be finite and nonnegative", ErrInvalidPriceCap)
	}
	switch {
	case mode == nil:
		if row.MaxCIPPM > 0 {
			bounded := CacheCapBounded
			row.CacheCapMode = &bounded
		}
	case *mode == CacheCapUnlimited:
		row.MaxCIPPM = 0
	case *mode == CacheCapBounded && maxCIPPM == nil:
		return nil, fmt.Errorf("%w: bounded mode requires max_cippm", ErrInvalidPriceCap)
	case *mode != CacheCapBounded:
		return nil, fmt.Errorf("%w: unknown cache_cap_mode", ErrInvalidPriceCap)
	}

	// An old writer with no cache instruction must never overwrite the cap a
	// concurrent writer just confirmed. Omit both cache columns on conflict.
	columns := []string{"max_ip_pm", "max_oppm", "updated_at"}
	if row.CacheCapMode != nil {
		columns = append(columns, "max_c_ip_pm", "cache_cap_mode")
	}
	var saved UserModelPriceCap
	write := func(tx *gorm.DB) error {
		candidate := row // GORM fills timestamps on each attempt.
		if err := tx.Clauses(clause.OnConflict{
			Columns: []clause.Column{{Name: "user_id"}, {Name: "model"}}, DoUpdates: clause.AssignmentColumns(columns),
		}).Create(&candidate).Error; err != nil {
			return err
		}
		saved = UserModelPriceCap{}
		return tx.Where("user_id = ? AND model = ?", userID, model).Take(&saved).Error
	}
	for attempt := 0; ; attempt++ {
		err := p.db.Transaction(write)
		if err == nil {
			break
		}
		// InnoDB may roll back a contender for the secondary unique index.
		// Retry only an explicitly aborted transaction, with bounded jitter.
		var dbErr *mysql.MySQLError
		if attempt >= 7 || !errors.As(err, &dbErr) || (dbErr.Number != 1213 && dbErr.Number != 4060) {
			return nil, err
		}
		backoff := (time.Millisecond << attempt) * 2
		time.Sleep(backoff + rand.N(backoff))
	}
	p.invalidate(userID, model)
	return &saved, nil
}

func (p *UserPriceCapDB) invalidate(userID, model string) {
	p.cacheMu.Lock()
	defer p.cacheMu.Unlock()
	p.cache.Delete(priceCapCacheKey(userID, model))
}

// Delete removes the price cap for a user+model pair and invalidates the cache.
func (p *UserPriceCapDB) Delete(userID, model string) error {
	result := p.db.Where("user_id = ? AND model = ?", userID, model).Delete(&UserModelPriceCap{})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return errors.New("price cap not found")
	}
	p.invalidate(userID, model)
	return nil
}

// GetByUser returns all price caps configured for a user, ordered by model name.
func (p *UserPriceCapDB) GetByUser(userID string) ([]*UserModelPriceCap, error) {
	var caps []*UserModelPriceCap
	return caps, p.db.Where("user_id = ?", userID).Order("model").Find(&caps).Error
}
