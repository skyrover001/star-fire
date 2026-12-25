package models

import (
	"context"
	"time"

	"gorm.io/gorm"
	configs "star-fire/config"
)

// Shared only by successive selections for one request. Dynamic load and the
// selected owner's entitlement are still rechecked at reservation time.
type chatMetrics struct {
	ctx     context.Context
	members map[string]string
	scores  map[string]chatHistory
}

func (m *chatMetrics) query(db *gorm.DB) *gorm.DB {
	if m != nil && m.ctx != nil {
		return db.WithContext(m.ctx)
	}
	return db
}

type chatHistory struct{ stability, service float64 }

func (m *chatMetrics) membership(c *Client) string {
	if level := m.members[c.UserID]; level != "" {
		return level
	}
	return MembershipNormal
}

func (m *chatMetrics) limit(c *Client) int {
	return c.effectivePoolLimit(GetMaxConnections(m.membership(c)))
}

func (m *chatMetrics) loadMembers(s *Server, nodes []*Client) {
	if s.UserDB == nil || len(nodes) == 0 {
		return
	}
	if m.members == nil {
		m.members = make(map[string]string)
	}
	var ids []string
	for _, n := range nodes {
		if id := n.UserID; id != "" && m.members[id] == "" {
			m.members[id] = MembershipNormal
			ids = append(ids, id)
		}
	}
	for len(ids) > 0 {
		batch := ids[:min(len(ids), 900)]
		ids = ids[len(batch):]
		var users []User
		if err := m.query(s.UserDB.db).Select("id", "contributor_membership", "contributor_membership_expire_at").Where("id IN ?", batch).Find(&users).Error; err != nil {
			continue
		}
		now := time.Now()
		for i := range users {
			m.members[users[i].ID] = users[i].effectiveContributorMembership(now)
		}
	}
}

func (m *chatMetrics) available(s *Server, nodes []*Client, minScore float64) []*Client {
	return m.availableWithAffinity(s, nodes, minScore, nil)
}

// Legacy honors the resolved Personal binding before the balanced score floor,
// but it still has to pass the same capacity check as every other node.
func (m *chatMetrics) availableWithAffinity(s *Server, nodes []*Client, minScore float64, legacyAffinity *Client) []*Client {
	m.loadMembers(s, nodes)
	out := nodes[:0]
	for _, n := range nodes {
		if limit := m.limit(n); limit > 0 && n.GetActiveConnections() < int32(limit) {
			out = append(out, n)
		}
	}
	if minScore <= 0 {
		return out
	}
	m.loadHistory(s, out)
	qualified := out[:0]
	for _, n := range out {
		if n == legacyAffinity || m.score(s, n) >= minScore {
			qualified = append(qualified, n)
		}
	}
	return qualified
}

func (m *chatMetrics) loadHistory(s *Server, nodes []*Client) {
	if configs.Config.LBScoreOffline || len(nodes) == 0 {
		return
	}
	if m.scores == nil {
		m.scores = make(map[string]chatHistory, len(nodes))
	}
	var ids []string
	for _, n := range nodes {
		if _, ok := m.scores[n.ID]; !ok {
			ids = append(ids, n.ID)
		}
	}
	now := time.Now()
	for len(ids) > 0 {
		batch := ids[:min(len(ids), 900)]
		ids = ids[len(batch):]
		var stats map[string]*ClientStats
		var tokens map[string]int64
		if s.ClientStatsDB != nil {
			stats, _ = getStatsBatch(m.query(s.ClientStatsDB.db), batch)
		}
		if s.TokenUsageDB != nil {
			tokens, _ = totalTokensByClientIDs(m.query(s.TokenUsageDB.db), batch, time.Time{}, now)
		}
		for _, id := range batch {
			var online, disconnects int64
			if st := stats[id]; st != nil {
				online, disconnects = st.TotalOnlineSeconds, st.DisconnectCount
			}
			m.scores[id] = chatHistory{stabilityScore(online, disconnects), serviceScore(tokens[id], online)}
		}
	}
}

func (m *chatMetrics) score(s *Server, n *Client) float64 {
	if configs.Config.LBScoreOffline {
		return s.cachedPerfScore(n, m.limit(n))
	}
	h := m.scores[n.ID]
	return s.weightedPerfScore(n, m.limit(n), h.stability, h.service)
}
