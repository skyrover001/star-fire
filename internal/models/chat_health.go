package models

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"sync"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type ChatIsolation struct {
	Scope      string `gorm:"primaryKey;size:64"`
	Reason     string `gorm:"size:32"`
	Until      int64  // Unix milliseconds. A due row admits a single real inference probe.
	Revision   string `gorm:"size:36"`
	Probe      string `gorm:"size:36"`
	ProbeUntil int64
	Failures   int
}

type ChatHealthStore struct {
	mu         sync.RWMutex
	publishing map[string]chatScopeRead
	local      map[string]ChatIsolation
	nextSweep  time.Time
}

// Only retain publication counters while an admission can hold a stale SQL read.
type chatScopeRead struct {
	readers, revision int
}

func (h *ChatHealthStore) watch(keys []string) []int {
	revisions := make([]int, len(keys))
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.publishing == nil {
		h.publishing = make(map[string]chatScopeRead)
	}
	for i, key := range keys {
		r := h.publishing[key]
		revisions[i] = r.revision
		r.readers++
		h.publishing[key] = r
	}
	return revisions
}

func (h *ChatHealthStore) unwatch(keys []string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, key := range keys {
		r := h.publishing[key]
		r.readers--
		if r.readers == 0 {
			delete(h.publishing, key)
		} else {
			h.publishing[key] = r
		}
	}
}

func chatScopeKey(parts ...string) string {
	body, _ := json.Marshal(parts)
	digest := sha256.Sum256(body)
	return hex.EncodeToString(digest[:])
}

func (c ChatCandidate) healthKeys(model string) []string {
	keys := []string{}
	seen := map[string]bool{}
	for _, kind := range []string{"route", "node", "rate", "credential", "billing", "quota"} {
		key, _ := c.Scope(kind, model)
		if !seen[key] {
			keys = append(keys, key)
			seen[key] = true
		}
	}
	return keys
}

type ChatProbe struct {
	local, durable []ChatIsolation
	id             string
}

type ChatProbeOutcome int

const (
	ChatProbeReleased ChatProbeOutcome = iota
	ChatProbeSucceeded
	ChatProbeFailed
)

func cooling(r ChatIsolation, now time.Time) bool {
	return r.Until > now.UnixMilli() || r.ProbeUntil > now.UnixMilli()
}

var errChatIsolationBusy = errors.New("chat isolation changed during reservation")

// FilterChatHealth compacts a request-owned slice in place. Preview never claims a probe.
func (s *Server) FilterChatHealth(ctx context.Context, list []ChatCandidate, model string, now time.Time) ([]ChatCandidate, error) {
	if len(list) == 0 {
		return list, nil
	}
	if s.DB == nil {
		return nil, errors.New("chat isolation database unavailable")
	}
	keys := make([][]string, len(list))
	unique := make([]string, 0, len(list)*4)
	blocked := make(map[string]bool, len(list)*4)
	for i, c := range list {
		keys[i] = c.healthKeys(model)
		for _, key := range keys[i] {
			if _, ok := blocked[key]; !ok {
				blocked[key] = false
				unique = append(unique, key)
			}
		}
	}
	// Keep each IN clause below SQLite's traditional bind parameter limit.
	for len(unique) > 0 {
		n := min(900, len(unique))
		var rows []ChatIsolation
		if err := s.DB.WithContext(ctx).Select("scope", "until", "probe_until").Where("scope IN ?", unique[:n]).Find(&rows).Error; err != nil {
			return nil, err
		}
		for _, r := range rows {
			blocked[r.Scope] = cooling(r, now)
		}
		unique = unique[n:]
	}
	h := &s.ChatHealth
	h.mu.RLock()
	defer h.mu.RUnlock()
	out := list[:0]
next:
	for i := range list {
		for _, key := range keys[i] {
			if blocked[key] || cooling(h.local[key], now) {
				continue next
			}
		}
		out = append(out, list[i])
	}
	return out, nil
}

// Admit checks persistent state before every dispatch. Preview is read-only.
// Conditional updates make half-open claims exclusive across gateway instances.
func (s *Server) AdmitChat(ctx context.Context, c ChatCandidate, model string, now time.Time, claim bool, lease time.Duration) (bool, ChatProbe, error) {
	var probe ChatProbe
	if s.DB == nil {
		return false, probe, errors.New("chat isolation database unavailable")
	}
	h := &s.ChatHealth
	keys := c.healthKeys(model)
	revisions := h.watch(keys)
	defer h.unwatch(keys)
	var rows []ChatIsolation
	if err := s.DB.WithContext(ctx).Where("scope IN ?", keys).Order("scope").Find(&rows).Error; err != nil {
		return false, ChatProbe{}, err
	}
	for _, r := range rows {
		if cooling(r, now) {
			return false, ChatProbe{}, nil
		}
	}
	// A local write may have moved into SQL after our snapshot. Retry selection
	// rather than admitting through that handoff gap.
	h.mu.RLock()
	for i, key := range keys {
		if h.publishing[key].revision != revisions[i] {
			h.mu.RUnlock()
			return false, ChatProbe{}, nil
		}
		if r, ok := h.local[key]; ok {
			if cooling(r, now) {
				h.mu.RUnlock()
				return false, ChatProbe{}, nil
			}
			probe.local = append(probe.local, r)
		}
	}
	h.mu.RUnlock()
	if !claim || len(probe.local)+len(rows) == 0 {
		return true, ChatProbe{}, nil
	}
	probe.id = uuid.NewString()
	probe.durable = rows
	until := now.Add(lease + time.Minute).UnixMilli()
	if len(rows) > 0 {
		err := s.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			for _, r := range rows {
				res := tx.Model(&ChatIsolation{}).Where("scope = ? AND revision = ? AND probe_until <= ?", r.Scope, r.Revision, now.UnixMilli()).Updates(map[string]any{"probe": probe.id, "probe_until": until})
				if res.Error != nil {
					return res.Error
				}
				if res.RowsAffected != 1 {
					return errChatIsolationBusy
				}
			}
			return nil
		})
		if errors.Is(err, errChatIsolationBusy) {
			return false, ChatProbe{}, nil
		}
		if err != nil {
			return false, ChatProbe{}, err
		}
	}
	h.mu.Lock()
	valid := true
	for i, key := range keys {
		if h.publishing[key].revision != revisions[i] {
			valid = false
			break
		}
		if live, ok := h.local[key]; ok {
			if cooling(live, now) {
				valid = false
				break
			}
			found := false
			for _, r := range probe.local {
				if live.Revision == r.Revision {
					found = true
					break
				}
			}
			if !found {
				valid = false
				break
			}
		}
	}
	if valid {
		for _, r := range probe.local {
			if h.local[r.Scope].Revision == r.Revision {
				r.Probe, r.ProbeUntil = probe.id, until
				h.local[r.Scope] = r
			}
		}
	}
	h.mu.Unlock()
	if !valid {
		clean, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		defer cancel()
		return false, ChatProbe{}, s.FinishChatProbe(clean, probe, ChatProbeReleased, now)
	}
	return true, probe, nil
}

// A supply failure can leave other claimed scopes unconfirmed (e.g. a 503
// while probing a quota pool). Re-arm those scopes using their own policy.
// Cancellation and unused reservations only release their claims.
func (s *Server) FinishChatProbe(ctx context.Context, p ChatProbe, outcome ChatProbeOutcome, now time.Time) error {
	if p.id == "" {
		return nil
	}
	h := &s.ChatHealth
	h.mu.Lock()
	for _, r := range p.local {
		if live := h.local[r.Scope]; live.Revision == r.Revision && live.Probe == p.id {
			switch outcome {
			case ChatProbeSucceeded:
				delete(h.local, r.Scope)
			case ChatProbeFailed:
				h.local[r.Scope] = live.cool(live.Reason, now, time.Time{}, false)
			default:
				live.Probe = ""
				live.ProbeUntil = 0
				h.local[r.Scope] = live
			}
		}
	}
	h.mu.Unlock()
	if len(p.durable) == 0 {
		return nil
	}
	db := s.DB.WithContext(ctx)
	q := db.Where("probe = ?", p.id)
	switch outcome {
	case ChatProbeSucceeded:
		return q.Delete(&ChatIsolation{}).Error
	case ChatProbeFailed:
		return db.Transaction(func(tx *gorm.DB) error {
			for _, r := range p.durable {
				next := r.cool(r.Reason, now, time.Time{}, true)
				err := tx.Model(&ChatIsolation{}).Where("scope = ? AND revision = ? AND probe = ?", r.Scope, r.Revision, p.id).
					Updates(map[string]any{"until": next.Until, "revision": next.Revision, "failures": next.Failures, "probe": "", "probe_until": 0}).Error
				if err != nil {
					return err
				}
			}
			return nil
		})
	}
	return q.Model(&ChatIsolation{}).Updates(map[string]any{"probe": "", "probe_until": 0}).Error
}

func (r ChatIsolation) cool(reason string, now, notBefore time.Time, durable bool) ChatIsolation {
	n := min(r.Failures+1, 12)
	if notBefore.IsZero() {
		base, limit := chatBackoff(reason, durable)
		multiplier := time.Duration(1 << (n - 1))
		delay := limit
		if base <= limit/multiplier {
			delay = base * multiplier
		}
		notBefore = now.Add(delay)
	}
	return ChatIsolation{Scope: r.Scope, Reason: reason, Revision: uuid.NewString(), Failures: n, Until: max(r.Until, notBefore.UnixMilli())}
}

func chatBackoff(reason string, durable bool) (time.Duration, time.Duration) {
	if durable {
		if reason == "credential_invalid" {
			const untilRotation = 100 * 365 * 24 * time.Hour
			return untilRotation, untilRotation
		}
		return 15 * time.Minute, 6 * time.Hour
	}
	switch reason {
	case "deployment_unavailable":
		return 5 * time.Second, 5 * time.Minute
	case "rate_limited", "credential_invalid", "balance_exhausted", "account_locked", "quota_exhausted":
		return time.Second, 30 * time.Second
	default:
		return 250 * time.Millisecond, 5 * time.Second
	}
}

func (s *Server) CoolChat(ctx context.Context, scope, reason string, now, notBefore time.Time, persist bool) error {
	h := &s.ChatHealth
	h.mu.Lock()
	if h.local == nil {
		h.local = make(map[string]ChatIsolation)
	}
	if !now.Before(h.nextSweep) {
		for key, r := range h.local {
			if max(r.Until, r.ProbeUntil) < now.Add(-10*time.Minute).UnixMilli() {
				delete(h.local, key)
			}
		}
		h.nextSweep = now.Add(time.Minute)
	}
	prev := h.local[scope]
	prev.Scope = scope
	row := prev.cool(reason, now, notBefore, persist)
	h.local[scope] = row
	h.mu.Unlock()
	if !persist {
		return nil
	}
	if s.DB == nil {
		return errors.New("chat isolation database unavailable")
	}
	err := s.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// Insert a seed before locking, including when two gateways see the first failure together.
		if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&ChatIsolation{Scope: scope}).Error; err != nil {
			return err
		}
		var old ChatIsolation
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("scope = ?", scope).Take(&old).Error; err != nil {
			return err
		}
		updated := old.cool(reason, now, notBefore, true)
		updated.Until = max(updated.Until, row.Until)
		return tx.Save(&updated).Error
	})
	if err == nil {
		h.mu.Lock()
		if r, ok := h.publishing[scope]; ok {
			r.revision++
			h.publishing[scope] = r
		}
		if h.local[scope].Revision == row.Revision {
			delete(h.local, scope)
		}
		h.mu.Unlock()
	} // failed writes remain protective on this gateway
	return err
}
