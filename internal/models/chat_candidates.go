package models

import (
	"math"
	"net/url"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	configs "star-fire/config"
	"star-fire/pkg/public"
)

type ChatCandidate struct {
	Key, BackendID, RouteID, Generation, Format string
	Quote                                       ChatPrice
	Model                                       *public.Model
	Direct                                      *DirectBackend
	Node                                        *Client
	Binding                                     configs.ChatSupplyBinding
	poolLimit                                   int // eligibility snapshot for DB-free previews
}

type ChatSelection struct {
	Model, UserID, Routing, AffinityID string
	AffinityRoute, AffinityGeneration  string
	Ambiguous                          bool
	metrics                            *chatMetrics
	Cap                                ChatPrice
	MaxLatency                         int
	MinStability                       float64
	Direct                             bool
	Bindings                           map[string]configs.ChatSupplyBinding
}

func (p ChatSelection) bind(c ChatCandidate) ChatCandidate {
	b := p.Bindings[c.Key]
	// A node ID is not an authenticated owner identity. An unpinned binding
	// must additionally cover every engine the old node can dispatch to.
	if c.Node == nil || (b.OwnerID != "" && b.OwnerID == c.Node.UserID && (c.RouteID != "" || b.AllEngines)) {
		c.Binding = b
	}
	return c
}

// PickLegacyChat keeps the legacy pool order across all three chat protocols.
func (s *Server) PickLegacyChat(p ChatSelection, exclude map[string]bool, affinity *Client) (*Client, *DirectBackend) {
	if p.metrics == nil {
		p.metrics = new(chatMetrics)
	}
	if p.Routing == "cost" {
		p.Direct = configs.Config.DirectBackendsEnabled
		return s.pickCheapest(p, exclude, affinity)
	}
	if configs.Config.DirectBackendsEnabled {
		if b := s.pickDirect(p, exclude); b != nil {
			return nil, b
		}
	}
	if affinity != nil && !exclude[affinity.ID] {
		return affinity, nil
	}
	var minScore float64
	if p.Routing == "balanced" {
		minScore = configs.Config.LBBalancedMinScore
	}
	return s.selectCommunity(p, exclude, minScore, tolerancePredicates(p.MaxLatency, p.MinStability)), nil
}

// ChatCandidates snapshots only eligible identities. Repeated calls can tighten
// the initial set; a newly connected supplier cannot join a request in flight.
func (s *Server) ChatCandidates(p ChatSelection) []ChatCandidate {
	var out []ChatCandidate
	if p.Direct && configs.Config.DirectBackendsEnabled {
		s.directBackendsMu.RLock()
		for _, b := range s.directBackends[p.Model] {
			i, o, ci, ok := b.PriceFor(p.Model)
			q := ChatPrice{i, o, ci}
			if !ok || !p.Cap.Allows(q) || !b.IsHealthy() || b.InCooldown() || int(b.GetActive()) >= max(1, b.MaxConns) {
				continue
			}
			id := "direct:" + url.PathEscape(b.ID)
			out = append(out, p.bind(ChatCandidate{Key: id, BackendID: "direct:" + b.ID, Format: public.FormatOpenAI, Direct: b, Quote: q, Generation: b.UpdatedAt.UTC().Format(time.RFC3339Nano)}))
		}
		s.directBackendsMu.RUnlock()
	}
	if p.metrics == nil {
		p.metrics = new(chatMetrics)
	}
	registry, _ := s.clients.Load().(map[string]map[string]*Client)
	var nodes []*Client
	inventory := make(map[*Client]*public.Model, len(registry[p.Model]))
	for _, n := range registry[p.Model] {
		if !clientOnline(n) || (configs.Config.LBCooldownEnabled && n.InCooldown()) || !maxLatencyPredicate(p.MaxLatency)(n, p.Model) || !minStabilityPredicate(p.MinStability)(n, p.Model) {
			continue
		}
		m := n.ModelSnapshot(p.Model)
		if m == nil || isEmbeddingInventoryModel(m) || !p.Cap.Allows(ChatPrice{m.IPPM, m.OPPM, m.CIPPM}) {
			continue
		}
		inventory[n] = m
		nodes = append(nodes, n)
	}
	var minScore float64
	if p.Routing == "balanced" {
		minScore = configs.Config.LBBalancedMinScore
	}
	for _, n := range p.metrics.available(s, nodes, minScore) {
		m := inventory[n]
		q := ChatPrice{m.IPPM, m.OPPM, m.CIPPM}
		base := ChatCandidate{Key: "personal:" + url.PathEscape(n.ID), BackendID: n.ID, Format: m.UpstreamFormat, Model: m, Node: n, Quote: q, poolLimit: p.metrics.limit(n)}
		if base.Format == "" {
			base.Format = public.FormatOpenAI
		}
		if len(m.Routes) == 0 {
			out = append(out, p.bind(base))
			continue
		}
		seen := make(map[string]int, len(m.Routes))
		for _, r := range m.Routes {
			seen[r.ID]++
		}
		for _, r := range m.Routes {
			if r.ID == "" || r.Generation == "" || len(r.ID) > 128 || len(r.Generation) > 128 || seen[r.ID] != 1 {
				continue
			}
			c := base
			c.Key += "/" + url.PathEscape(r.ID)
			c.RouteID, c.Generation, c.Format = r.ID, r.Generation, r.Format
			out = append(out, p.bind(c))
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out
}

// PickChat preserves the existing pool order and same-price quality contest.
// Preview uses deterministic scoring without advancing RR, RNG or affinity.
func (s *Server) PickChat(p ChatSelection, candidates []ChatCandidate, preview bool) *ChatCandidate {
	return s.pickChat(p, candidates, preview, "", true)
}

// PickChatRetry applies the normal cost layer before preferring the route we waited for.
func (s *Server) PickChatRetry(p ChatSelection, candidates []ChatCandidate, again string, migrate bool) *ChatCandidate {
	return s.pickChat(p, candidates, false, again, migrate)
}

func (s *Server) pickChat(p ChatSelection, candidates []ChatCandidate, preview bool, again string, migrate bool) *ChatCandidate {
	minPrice := math.Inf(1)
	for _, c := range candidates {
		minPrice = math.Min(minPrice, costPrice(c.Quote.IPPM, c.Quote.OPPM))
	}
	var direct *ChatCandidate
	var affinity, quality *Client
	var nodes []*Client
	byNode := map[*Client][]*ChatCandidate{}
	load := math.Inf(1)
	for i := range candidates {
		c := &candidates[i]
		if p.Routing == "cost" && costPrice(c.Quote.IPPM, c.Quote.OPPM)-minPrice > 1e-9 {
			continue
		}
		if again != "" {
			if c.Key == again {
				return c
			}
			if !migrate {
				continue
			}
		}
		if b := c.Direct; b != nil {
			ratio := float64(b.GetActive()) / float64(max(1, b.MaxConns))
			if direct == nil || ((p.Routing == "cost" || b.Priority == direct.Direct.Priority) && ratio < load) || (p.Routing != "cost" && b.Priority < direct.Direct.Priority) {
				direct, load = c, ratio
			}
			continue
		}
		byNode[c.Node] = append(byNode[c.Node], c)
		if len(byNode[c.Node]) > 1 {
			continue
		}
		nodes = append(nodes, c.Node)
		if p.AffinityID != "" && p.AffinityID == c.BackendID {
			rate := configs.Config.AffinitySoftLimitRate
			if rate <= 0 || rate > 1 {
				rate = 0.9
			}
			if c.Node.GetActiveConnections() < max(1, int32(float64(c.poolLimit)*rate)) {
				affinity = c.Node
			}
		}
	}
	if len(nodes) == 0 || (p.Routing != "cost" && direct != nil) {
		return direct
	}
	choose := func(n *Client) *ChatCandidate {
		return pickChatEngine(p.Model, byNode[n], preview)
	}
	if affinity != nil {
		if p.AffinityRoute != "" && p.AffinityGeneration != "" {
			for _, c := range byNode[affinity] {
				if c.RouteID == p.AffinityRoute && c.Generation == p.AffinityGeneration {
					return c
				}
			}
		}
		return choose(affinity)
	}
	if p.metrics == nil {
		p.metrics = new(chatMetrics)
	}
	score := func(n *Client) float64 {
		if !preview {
			return p.metrics.score(s, n)
		}
		limit := byNode[n][0].poolLimit
		if limit == 0 {
			limit = n.effectivePoolLimit(GetMaxConnections(MembershipNormal))
		}
		return s.cachedPerfScore(n, limit)
	}
	if p.Routing == "cost" && direct != nil {
		if !preview {
			p.metrics.loadMembers(s, nodes)
			p.metrics.loadHistory(s, nodes)
		}
		best := -1.0
		for _, n := range nodes {
			if v := score(n); v > best {
				best, quality = v, n
			}
		}
		if best >= s.directQualityScore(direct.Direct) {
			return choose(quality)
		}
		return direct
	}
	if n := configs.Config.LBHRWSubsetSize; p.Routing != "cost" && n > 0 && n < len(nodes) {
		nodes = hrwSubset(p.UserID, nodes, n)
	}
	if len(nodes) == 1 {
		return choose(nodes[0])
	}
	if preview {
		return choose(s.previewChatNode(p, nodes, score))
	}
	if p.Routing == "cost" {
		return choose(s.pickSmartWithMetrics(p.Model, nodes, p.metrics))
	}
	return choose(s.pick(p.Model, nodes, p.metrics))
}

// Only the winning node spends a turn. ChatCandidates supplies stable key order,
// and retry filtering can remove arbitrary routes from that order.
func pickChatEngine(model string, routes []*ChatCandidate, preview bool) *ChatCandidate {
	if len(routes) == 0 {
		return nil
	}
	if len(routes) == 1 {
		return routes[0]
	}
	turns := &routes[0].Node.chatRouteTurns
	v, ok := turns.Load(model)
	if !ok {
		if preview {
			return routes[0]
		}
		v, _ = turns.LoadOrStore(model, new(atomic.Uint64))
	}
	cursor := v.(*atomic.Uint64)
	var turn uint64
	if preview {
		turn = cursor.Load()
	} else {
		turn = cursor.Add(1) - 1
	}
	return routes[turn%uint64(len(routes))]
}

func (s *Server) previewChatNode(p ChatSelection, nodes []*Client, score func(*Client) float64) *Client {
	if p.Routing != "cost" {
		switch s.LoadBalanceAlgorithm {
		case "round-robin":
			sort.Slice(nodes, func(i, j int) bool { return nodes[i].ID < nodes[j].ID })
			s.clientRBMu.RLock()
			index := s.clientRoundRobinIndex[p.Model]
			s.clientRBMu.RUnlock()
			return nodes[index%len(nodes)]
		case "min-conn":
			return s.pick(p.Model, nodes, p.metrics)
		case "random":
			return hrwSubset(p.UserID, nodes, 1)[0]
		}
	}
	// Approximate smart's first stage without jitter or the membership lottery.
	best := nodes[0]
	high := score(best)
	for _, n := range nodes[1:] {
		v := score(n)
		if v-high >= 0.01 || (math.Abs(v-high) < 0.01 && n.GetCacheHitEMA() > best.GetCacheHitEMA()) {
			best, high = n, v
		}
	}
	return best
}

// ReserveLegacyChat shares the owner's live capacity recheck with later scans.
func (s *Server) ReserveLegacyChat(p ChatSelection, c *Client) *public.Model {
	return s.reserveClient(c, p.Model, p.metrics, nil)
}

// ReserveChat rechecks the ranked revision under its registry lock. The owner
// releases exactly this snapshot after the attempt (including failed dispatch).
func (s *Server) ReserveChat(p ChatSelection, c ChatCandidate) bool {
	if b := c.Direct; b != nil {
		i, o, ci, ok := b.PriceFor(p.Model)
		q := ChatPrice{i, o, ci}
		return p.Direct && ok && q == c.Quote && p.Cap.Allows(q) && s.ReserveDirect(b, p.Model)
	}
	return s.reserveClient(c.Node, p.Model, p.metrics, func(m *public.Model) bool {
		if (ChatPrice{m.IPPM, m.OPPM, m.CIPPM}) != c.Quote || !p.Cap.Allows(c.Quote) || !maxLatencyPredicate(p.MaxLatency)(c.Node, p.Model) || !minStabilityPredicate(p.MinStability)(c.Node, p.Model) {
			return false
		}
		if c.RouteID == "" {
			return len(m.Routes) == 0 && m.Engine == c.Model.Engine && m.UpstreamFormat == c.Model.UpstreamFormat
		}
		for _, r := range m.Routes {
			if r.ID == c.RouteID && r.Generation == c.Generation && r.Format == c.Format {
				return true
			}
		}
		return false
	}) != nil
}

// ReserveDirect claims a slot on the exact inventory revision picked by either router.
func (s *Server) ReserveDirect(b *DirectBackend, model string) bool {
	s.directBackendsMu.RLock()
	defer s.directBackendsMu.RUnlock()
	if !configs.Config.DirectBackendsEnabled || !b.IsHealthy() || b.InCooldown() {
		return false
	}
	for _, live := range s.directBackends[model] {
		if live == b {
			return b.tryReserve()
		}
	}
	return false
}

// Scope returns a trusted key, and whether it proves independence across
// candidates. Route keys still isolate A when account information is absent.
func (c ChatCandidate) Scope(kind, model string) (string, bool) {
	b := c.Binding
	var ref, version, partition string
	switch kind {
	case "node":
		return chatScopeKey(kind, c.BackendID), false
	case "credential":
		ref, version = b.Credential, b.CredentialVersion
		if version == "" {
			ref = ""
		}
	case "billing":
		ref = b.Billing
	case "quota":
		ref = b.Quota
		if b.QuotaPerModel {
			partition = model
		}
	case "rate":
		ref = b.Rate
		if b.RatePerModel {
			partition = model
		}
	}
	if ref != "" && b.Provider != "" && b.Domain != "" {
		return chatScopeKey(kind, b.Domain, strings.ToLower(b.Provider), ref, version, partition), true
	}
	return chatScopeKey("route", c.Key, model), false
}
