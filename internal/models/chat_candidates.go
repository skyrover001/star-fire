package models

import (
	"crypto/sha256"
	"encoding/binary"
	"iter"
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
	Formats                                     public.ChatFormats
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
	AffinityFallback                   AffinityTarget
	SessionKey                         string // tenant- and model-scoped digest for unified affinity
	UnifiedAffinity, AffinityDirect    bool
	Ambiguous                          bool
	metrics                            *chatMetrics
	tierPrice                          *float64 // fixed across pre-dispatch rescans after a compatible pick
	Cap                                ChatPrice
	MaxLatency                         int
	MinStability                       float64
	Stream                             bool
	Direct                             bool
	Bindings                           map[string]configs.ChatSupplyBinding
}

// directLatencyMs returns the request latency sample used by request-level
// tolerance. Streaming requests use TTFT; non-streaming requests use the full
// response latency. A missing request sample falls back to the health-check
// RTT so a newly registered backend is not silently excluded.
func (b *DirectBackend) directLatencyMs(stream bool) float64 {
	if b == nil {
		return 0
	}
	if stream {
		if v := b.GetTTFTEMA(); v > 0 {
			return v
		}
	} else if v := b.GetResponseEMA(); v > 0 {
		return v
	}
	return b.GetLatencyEMA()
}

func directLatencyPredicate(maxLatencyMs int, stream bool) func(*DirectBackend) bool {
	return func(b *DirectBackend) bool {
		if maxLatencyMs <= 0 {
			return true
		}
		if b == nil {
			return false
		}
		latency := b.directLatencyMs(stream)
		return latency == 0 || latency <= float64(maxLatencyMs)
	}
}

func (c ChatCandidate) AffinityTarget() AffinityEntry {
	if c.Direct != nil {
		return AffinityEntry{ClientID: c.BackendID, IsDirect: true, Generation: c.Direct.affinityGeneration}
	}
	return AffinityEntry{ClientID: c.BackendID, RouteID: c.RouteID, Generation: c.Generation}
}

func (p ChatSelection) MatchesAffinity(c ChatCandidate) bool {
	if p.AffinityID == "" || p.AffinityID != c.BackendID || p.AffinityDirect != (c.Direct != nil) {
		return false
	}
	if !p.UnifiedAffinity {
		return true
	}
	target := c.AffinityTarget()
	return target.RouteID == p.AffinityRoute && target.Generation == p.AffinityGeneration
}

func (p ChatSelection) MatchesFallback(c ChatCandidate) bool {
	return p.UnifiedAffinity && p.AffinityFallback.ClientID != "" && p.AffinityFallback == c.AffinityTarget().target()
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
	out := s.chatCandidates(p, nil)
	sort.SliceStable(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out
}

func (s *Server) chatCandidates(p ChatSelection, legacyAffinity *Client) []ChatCandidate {
	var out []ChatCandidate
	if p.Direct && configs.Config.DirectBackendsEnabled {
		s.directBackendsMu.RLock()
		for _, b := range s.directBackends[p.Model] {
			candidate, ok := b.ChatCandidate(p.Model)
			if !ok || !p.Cap.Allows(candidate.Quote) || !b.IsHealthy() || b.InCooldown() || int(b.GetActive()) >= max(1, b.MaxConns) || !directLatencyPredicate(p.MaxLatency, p.Stream)(b) {
				continue
			}
			out = append(out, p.bind(candidate))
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
		if !clientOnline(n) || (configs.Config.LBCooldownEnabled && n.InCooldown()) || !p.withinTolerance(n) {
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
	for _, n := range p.metrics.availableWithAffinity(s, nodes, minScore, legacyAffinity) {
		out = p.appendChatRoutes(out, n, inventory[n], p.metrics.limit(n))
	}
	return out
}

func (b *DirectBackend) ChatCandidate(model string) (ChatCandidate, bool) {
	quote, formats, ok := b.modelOffer(model)
	return ChatCandidate{Key: "direct:" + url.PathEscape(b.ID), BackendID: "direct:" + b.ID, Format: formats[0], Formats: formats, Direct: b, Quote: quote, Generation: b.UpdatedAt.UTC().Format(time.RFC3339Nano)}, ok
}

// Eligibility and dispatch must see the same valid pins. Only unpinned nodes
// can use model-level capabilities instead of an individual route's formats.
func chatRoutes(m *public.Model) iter.Seq[public.ChatRoute] {
	return func(yield func(public.ChatRoute) bool) {
		if len(m.Routes) == 0 {
			yield(public.ChatRoute{Formats: m.UpstreamFormats.WithDefault(m.UpstreamFormat)})
			return
		}
		seen := make(map[string]int, len(m.Routes))
		for _, r := range m.Routes {
			seen[r.ID]++
		}
		for _, r := range m.Routes {
			if r.ID == "" || r.Generation == "" || len(r.ID) > 128 || len(r.Generation) > 128 || seen[r.ID] != 1 {
				continue
			}
			r.Formats = r.Formats.WithDefault(r.Format)
			if !yield(r) {
				return
			}
		}
	}
}

func validChatModel(m *public.Model) bool {
	if m == nil || isEmbeddingInventoryModel(m) {
		return false
	}
	for range chatRoutes(m) {
		return true
	}
	return false
}

func (p ChatSelection) appendChatRoutes(out []ChatCandidate, n *Client, m *public.Model, limit int) []ChatCandidate {
	base := ChatCandidate{Key: "personal:" + url.PathEscape(n.ID), BackendID: n.ID, Model: m, Node: n, Quote: ChatPrice{m.IPPM, m.OPPM, m.CIPPM}, poolLimit: limit}
	for r := range chatRoutes(m) {
		c := base
		if r.ID != "" {
			c.Key += "/" + url.PathEscape(r.ID)
			c.RouteID, c.Generation = r.ID, r.Generation
		}
		c.Formats, c.Format = r.Formats, r.Formats[0]
		out = append(out, p.bind(c))
	}
	return out
}

// PickLegacyChatRoute keeps the node as the control group's scheduling unit.
// A multi-format engine gets exactly one turn, regardless of its format count.
func (p ChatSelection) PickLegacyChatRoute(n *Client, m *public.Model) *ChatCandidate {
	routes := p.appendChatRoutes(nil, n, m, 0)
	engines := make([]*ChatCandidate, len(routes))
	for i := range routes {
		engines[i] = &routes[i]
	}
	return pickChatEngine(p.Model, engines, false)
}

// PickChat preserves the existing pool order and same-price quality contest.
// Preview uses deterministic scoring without advancing RR, RNG or affinity.
func (s *Server) PickChat(p ChatSelection, candidates []ChatCandidate, preview bool) *ChatCandidate {
	return s.pickChat(p, candidates, chatPick{preview: preview})
}

// PickChatRetry applies the normal cost layer before preferring the route we waited for.
func (s *Server) PickChatRetry(p ChatSelection, candidates []ChatCandidate, again string, migrate bool) *ChatCandidate {
	return s.pickChat(p, candidates, chatPick{again: again, migrate: migrate})
}

type chatPick struct {
	preview, migrate bool
	again            string
	anchorFor        public.ChatFormats
	draw             *chatNodeDraw
}

func (c ChatCandidate) supports(format string) bool {
	return c.Formats.WithDefault(c.Format).Supports(format)
}

func (c ChatCandidate) price() float64 {
	return costPrice(c.Quote.IPPM, c.Quote.OPPM)
}

func preferredTierFormat(candidates []ChatCandidate, price float64, preferred public.ChatFormats) string {
	for _, format := range preferred.List() {
		for _, c := range candidates {
			if math.Abs(c.price()-price) <= chatPriceTolerance && c.supports(format) {
				return format
			}
		}
	}
	return ""
}

// PickTierChat applies protocol preferences within the ordinary router's price.
// Only an initial mismatch is a bad request; losing a slot or quote after a
// compatible pick is an availability failure, not a new price decision.
func (s *Server) PickTierChat(p *ChatSelection, candidates []ChatCandidate, preferred public.ChatFormats, preview bool) (winner *ChatCandidate, incompatible bool) {
	if len(candidates) == 0 {
		return nil, false
	}
	anchor := p.tierPrice
	pick := chatPick{preview: preview}
	if anchor == nil {
		low, high := math.Inf(1), 0.0
		for _, c := range candidates {
			price := c.price()
			low, high = min(low, price), max(high, price)
		}
		price := low
		if p.Routing != "cost" && high-low > chatPriceTolerance {
			// A mixed-price pool may be decided by affinity, priority or node LB.
			// Keep a compatible winner rather than drawing again from a smaller pool.
			pick.anchorFor, pick.draw = preferred, new(chatNodeDraw)
			winner = s.pickChat(*p, candidates, pick)
			if winner == nil {
				return nil, false
			}
			price = winner.price()
			pick.anchorFor = public.ChatFormats{}
		}
		anchor = &price
	}
	format := preferredTierFormat(candidates, *anchor, preferred)
	if format == "" {
		return nil, p.tierPrice == nil
	}
	if winner == nil || !winner.supports(format) {
		var compatible []ChatCandidate
		for _, c := range candidates {
			if math.Abs(c.price()-*anchor) <= chatPriceTolerance && c.supports(format) {
				compatible = append(compatible, c)
			}
		}
		winner = s.pickChat(*p, compatible, pick)
	}
	if !preview && winner != nil {
		p.tierPrice = anchor
	}
	return winner, false
}

// Legacy uses registry order for ties, excludes whole nodes and has no Direct affinity.
func (s *Server) PickLegacyTierChat(p *ChatSelection, exclude map[string]bool, affinity *Client, preferred public.ChatFormats) (*ChatCandidate, bool) {
	p.Direct = configs.Config.DirectBackendsEnabled
	p.AffinityID = ""
	if affinity != nil {
		p.AffinityID = affinity.ID
	}
	list := s.chatCandidates(*p, affinity)
	eligible := list[:0]
	for _, c := range list {
		if !exclude[c.BackendID] {
			eligible = append(eligible, c)
		}
	}
	return s.PickTierChat(p, eligible, preferred, false)
}

func (s *Server) pickChat(p ChatSelection, candidates []ChatCandidate, pick chatPick) *ChatCandidate {
	preview := pick.preview
	minPrice := math.Inf(1)
	if p.Routing == "cost" {
		if p.tierPrice != nil {
			minPrice = *p.tierPrice
		} else {
			for _, c := range candidates {
				minPrice = math.Min(minPrice, c.price())
			}
		}
	}
	var direct, sticky, fallback, rendezvous *ChatCandidate
	var bestHash uint64
	useHRW := p.UnifiedAffinity && p.SessionKey != "" && (p.Routing == "stability" || p.Routing == "balanced")
	rate := configs.Config.AffinitySoftLimitRate
	if rate <= 0 || rate > 1 {
		rate = 0.9
	}
	var affinity, quality *Client
	var nodes []*Client
	byNode := map[*Client][]*ChatCandidate{}
	load := math.Inf(1)
	for i := range candidates {
		c := &candidates[i]
		if p.Routing == "cost" && c.price()-minPrice > chatPriceTolerance {
			continue
		}
		if pick.again != "" {
			if c.Key == pick.again {
				return c
			}
			if !pick.migrate {
				continue
			}
		}
		if b := c.Direct; b != nil {
			ratio := float64(b.GetActive()) / float64(max(1, b.MaxConns))
			if p.UnifiedAffinity && ratio < rate {
				if p.MatchesAffinity(*c) {
					sticky = c
				} else if p.MatchesFallback(*c) {
					fallback = c
				}
			}
			if direct == nil || (p.Routing != "cost" && b.Priority < direct.Direct.Priority) {
				direct, load, rendezvous = c, ratio, nil
			} else if p.Routing == "cost" || b.Priority == direct.Direct.Priority {
				if ratio < load {
					direct, load = c, ratio
				}
			} else {
				continue
			}
			// Rank only within the best priority tier. If the whole tier is
			// above the soft limit, keep its least-loaded eligible backend.
			if useHRW && sticky == nil && ratio < rate {
				sum := sha256.Sum256([]byte(p.SessionKey + "\x00" + c.Key))
				h := binary.BigEndian.Uint64(sum[:8])
				if rendezvous == nil || h > bestHash || h == bestHash && c.Key < rendezvous.Key {
					rendezvous, bestHash = c, h
				}
			}
			continue
		}
		if !p.UnifiedAffinity {
			// Preserve the legacy Personal path's whole-slot threshold on rollback.
			if p.MatchesAffinity(*c) && c.Node.GetActiveConnections() < max(1, int32(float64(c.poolLimit)*rate)) {
				affinity = c.Node
			}
		} else if float64(c.Node.GetActiveConnections())/float64(max(1, c.poolLimit)) < rate {
			if p.MatchesAffinity(*c) {
				sticky = c
			} else if p.MatchesFallback(*c) {
				fallback = c
			}
		}
		byNode[c.Node] = append(byNode[c.Node], c)
		if len(byNode[c.Node]) == 1 {
			nodes = append(nodes, c.Node)
		}
	}
	if sticky != nil {
		return sticky
	}
	if fallback != nil {
		return fallback
	}
	if rendezvous != nil {
		return rendezvous
	}
	if len(nodes) == 0 || (p.Routing != "cost" && direct != nil) {
		return direct
	}
	choose := func(n *Client) *ChatCandidate {
		routes := byNode[n]
		if pick.anchorFor[0] != "" && len(routes) > 0 {
			// Engines share the node's price. Don't advance its Chat cursor
			// when another node at this price can handle native Responses.
			first := routes[0]
			format := preferredTierFormat(candidates, first.price(), pick.anchorFor)
			eligible := routes[:0]
			for _, c := range routes {
				if c.supports(format) {
					eligible = append(eligible, c)
				}
			}
			if len(eligible) == 0 {
				return first
			}
			routes = eligible
		}
		return pickChatEngine(p.Model, routes, preview)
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
		return choose(s.previewChatNode(p, nodes, score, pick.draw))
	}
	if p.Routing == "cost" {
		return choose(s.pickSmartWithMetrics(p.Model, nodes, p.metrics))
	}
	return choose(s.pickWithDraw(p.Model, nodes, p.metrics, pick.draw))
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

func (s *Server) previewChatNode(p ChatSelection, nodes []*Client, score func(*Client) float64, draw *chatNodeDraw) *Client {
	if p.Routing != "cost" {
		switch s.LoadBalanceAlgorithm {
		case "round-robin":
			return s.pickRoundRobin(p.Model, nodes, true, draw)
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

func (p ChatSelection) withinTolerance(c *Client) bool {
	return maxLatencyPredicate(p.MaxLatency)(c, p.Model) && minStabilityPredicate(p.MinStability)(c, p.Model)
}

// ReserveLegacyChat shares the owner's live capacity recheck with later scans.
func (s *Server) ReserveLegacyChat(p ChatSelection, c *Client) *public.Model {
	return s.reserveClient(c, p.Model, p.metrics, func(m *public.Model) bool {
		return p.withinTolerance(c) && validChatModel(m)
	})
}

// ReserveChat rechecks the ranked revision under its registry lock. The owner
// releases exactly this snapshot after the attempt (including failed dispatch).
func (s *Server) ReserveChat(p ChatSelection, c ChatCandidate) bool {
	if b := c.Direct; b != nil {
		q, formats, ok := b.modelOffer(p.Model)
		return p.Direct && ok && q == c.Quote && p.Cap.Allows(q) && formats.Supports(c.Format) && s.reserveDirectWithTolerance(b, p.Model, p.MaxLatency, p.Stream)
	}
	return s.reserveClient(c.Node, p.Model, p.metrics, func(m *public.Model) bool {
		if (ChatPrice{m.IPPM, m.OPPM, m.CIPPM}) != c.Quote || !p.Cap.Allows(c.Quote) || !p.withinTolerance(c.Node) {
			return false
		}
		if c.RouteID == "" {
			live := m.UpstreamFormats.WithDefault(m.UpstreamFormat)
			return len(m.Routes) == 0 && m.Engine == c.Model.Engine && live == c.Model.UpstreamFormats.WithDefault(c.Model.UpstreamFormat) && live.Supports(c.Format)
		}
		for _, r := range m.Routes {
			if r.ID == c.RouteID && r.Generation == c.Generation && r.Formats.WithDefault(r.Format).Supports(c.Format) {
				return true
			}
		}
		return false
	}) != nil
}

// ReserveDirect claims a slot on the exact inventory revision picked by either router.
func (s *Server) ReserveDirect(b *DirectBackend, model string) bool {
	return s.reserveDirectWithTolerance(b, model, 0, false)
}

// ReserveDirectWithTolerance repeats the request-level eligibility checks at
// reservation time, after the candidate snapshot has been selected.
func (s *Server) ReserveDirectWithTolerance(b *DirectBackend, model string, maxLatencyMs int, stream bool) bool {
	return s.reserveDirectWithTolerance(b, model, maxLatencyMs, stream)
}

func (s *Server) reserveDirectWithTolerance(b *DirectBackend, model string, maxLatencyMs int, stream bool) bool {
	s.directBackendsMu.RLock()
	defer s.directBackendsMu.RUnlock()
	if !configs.Config.DirectBackendsEnabled || !b.IsHealthy() || b.InCooldown() || !directLatencyPredicate(maxLatencyMs, stream)(b) {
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
	// Local route failures belong to the endpoint that actually handled the request.
	if c.Direct != nil && c.Direct.affinityGeneration != "" {
		return chatScopeKey("route", c.Key, model, c.Direct.affinityGeneration), false
	}
	return chatScopeKey("route", c.Key, model), false
}
