package models

import (
	"context"
	"fmt"
	"hash/fnv"
	"log"
	"maps"
	"math"
	"math/rand"
	"net/http"
	"sort"
	configs "star-fire/config"
	"star-fire/pkg/public"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/sashabaranov/go-openai"
	"gorm.io/gorm"
)

type MailService struct {
	SMTPServer   string
	SMTPPort     int
	SMTPUsername string
	SMTPPassword string
	FromAddress  string
}

type Server struct {
	clientsMu    sync.RWMutex
	clients      atomic.Value       // stores map[string]map[string]*Client
	nodes        map[string]*Client // current control connection, including nodes with no models
	clientSaveMu sync.Mutex

	clientRBMu            sync.RWMutex
	clientRoundRobinIndex map[string]int // for round-robin load balancing

	responsesMu sync.Mutex
	responses   map[string]*responseSocket

	Port               string
	RegisterTokenStore *RegisterTokenStore

	DB                  *gorm.DB
	APIKeyDB            *APIKeyDB
	UserDB              *UserDB
	TokenUsageDB        *TokenUsageDB
	ClientDB            *ClientDB
	ClientFingerprintDB *ClientFingerprintDB
	ClientStatsDB       *ClientStatsDB
	TrendDB             *TrendDB
	RechargeDB          *RechargeDB
	UserPriceCapDB      *UserPriceCapDB
	SystemConfigDB      *SystemConfigDB
	NotificationDB      *NotificationDB
	DirectBackendDB     *DirectBackendDB

	// Direct 固定后端注册表（model name → backends，同一 backend 可出现在多个 model 桶）
	directBackendsMu sync.RWMutex
	directBackends   map[string][]*DirectBackend
	directPools      map[string]*int32
	ChatHealth       ChatHealthStore

	// P2: 会话亲和存储（nil = 未开启）
	Affinity AffinityStore

	// 消费者端限流器（RPM/TPM）
	RateLimiter *RateLimiter

	// reasoning 状态存储：思考模型工具循环续接需要回传 reasoning_content，而 Codex
	// 只回传加密内容，故网关在此保存上一轮模型输出的 reasoning_content。
	// key: 会话标识（Responses 的 prompt_cache_key）→ tool_call_id → reasoning_text。
	reasoningMu sync.RWMutex
	reasoning   map[string]map[string]string

	LoadBalanceAlgorithm string // Load balancing algorithm, e.g., "round-robin", "random", etc.

	MailService *MailService // optional, for sending emails

	Conf *configs.Configuration
}

func NewServer() *Server {
	gormDB, err := OpenDatabase()
	if err != nil {
		log.Fatalf("init database failed: %v", err)
	}
	log.Printf("database: %s (max_open=%d, max_idle=%d)",
		map[bool]string{true: "mysql", false: "sqlite"}[IsMySQL()],
		configs.Config.DBMaxOpenConns, configs.Config.DBMaxIdleConns)

	apiKeyDB := NewAPIKeyDB(gormDB)
	tokenUsageDB := NewTokenUsageDB(gormDB)
	userDB := NewUserDB(gormDB)
	clientDB := NewClientDB(gormDB)
	clientFingerprintDB := NewClientFingerprintDB(gormDB)
	clientStatsDB := NewClientStatsDB(gormDB)
	trendDB := NewTrendDB(gormDB)
	userPriceCapDB := NewUserPriceCapDB(gormDB)
	rechargeDB := NewRechargeDB(gormDB)
	systemConfigDB := NewSystemConfigDB(gormDB)
	notificationDB := NewNotificationDB(gormDB)
	directBackendDB := NewDirectBackendDB(gormDB)
	if err := gormDB.AutoMigrate(&ChatIsolation{}); err != nil {
		log.Printf("chat isolation schema unavailable: %v", err)
	}

	// 初始化默认用户
	err = userDB.InitDefaultUsers()
	if err != nil {
		log.Printf("init default user failed: %v", err)
	}

	server := &Server{
		Port:                  configs.Config.ServerPort,
		clientRoundRobinIndex: make(map[string]int),
		reasoning:             make(map[string]map[string]string),

		DB:                   gormDB,
		APIKeyDB:             apiKeyDB,
		UserDB:               userDB,
		TokenUsageDB:         tokenUsageDB,
		RegisterTokenStore:   NewRegisterTokenStore(),
		ClientDB:             clientDB,
		ClientFingerprintDB:  clientFingerprintDB,
		ClientStatsDB:        clientStatsDB,
		TrendDB:              trendDB,
		UserPriceCapDB:       userPriceCapDB,
		RechargeDB:           rechargeDB,
		SystemConfigDB:       systemConfigDB,
		NotificationDB:       notificationDB,
		DirectBackendDB:      directBackendDB,
		RateLimiter:          NewRateLimiter(),
		LoadBalanceAlgorithm: configs.Config.LBA, // default load balancing algorithm
		MailService: &MailService{
			SMTPServer:   configs.Config.EmailHost,
			SMTPPort:     configs.Config.EmailPort,
			SMTPUsername: configs.Config.EmailUser,
			SMTPPassword: configs.Config.EmailPassword,
			FromAddress:  configs.Config.EmailFrom,
		},
		Conf: &configs.Config,
	}
	server.clients.Store(make(map[string]map[string]*Client))

	go func() {
		ticker := time.NewTicker(1 * time.Hour)
		defer ticker.Stop()

		for range ticker.C {
			server.RegisterTokenStore.CleanupExpiredTokens()
			server.checkMembershipExpiry()
		}
	}()

	// P0: 打分离线化开启时，启动慢变维度分（stab/serv）后台刷新协程
	if configs.Config.LBScoreOffline {
		go server.runScoreRefresher()
	}

	// P1: Direct 固定后端开启时，载入注册表 + 启动健康检查
	if configs.Config.DirectBackendsEnabled {
		if err := server.LoadDirectBackends(); err != nil {
			log.Printf("load direct backends failed: %v", err)
		}
		go server.runDirectHealthCheck()
		go server.runDirectBackendRefresher()
	}

	// P2: 会话亲和开启时，初始化内存亲和存储 + 每分钟聚合日志
	if configs.Config.AffinityEnabled {
		server.Affinity = NewMemoryAffinityStore(
			time.Duration(configs.Config.AffinityTTLMin)*time.Minute,
			time.Duration(configs.Config.AffinityLeaseSec)*time.Second,
			configs.Config.AffinityMaxEntries)
		go server.runAffinityStatsLogger()
	}
	return server
}

// runAffinityStatsLogger 每分钟打印亲和聚合计数（单行，不刷屏）。
// hits 为查表命中；successful_hits 为统一亲和原绑定完整成功，两者均为上一分钟增量。
func (s *Server) runAffinityStatsLogger() {
	ticker := time.NewTicker(1 * time.Minute)
	defer ticker.Stop()
	for range ticker.C {
		if s.Affinity == nil {
			return
		}
		st := s.Affinity.Stats()
		log.Printf("[affinity] entries=%d hits=%d rebinds=%d evictions=%d miss_deletes=%d successful_hits=%d temporary_fallbacks=%d recoveries=%d promotions=%d",
			s.Affinity.Len(), st.Hits, st.Rebinds, st.Evictions, st.MissDeletes,
			st.SuccessfulHits, st.TemporaryFallbacks, st.Recoveries, st.Promotions)
	}
}

// runScoreRefresher 周期性批量刷新在线 client 的慢变维度分（stab/serv）。
func (s *Server) runScoreRefresher() {
	interval := time.Duration(configs.Config.ScoreRefreshInterval) * time.Second
	if interval <= 0 {
		interval = 30 * time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	s.refreshScoresOnce() // 启动先刷一轮，缩短冷启动中性值窗口
	for range ticker.C {
		s.refreshScoresOnce()
	}
}

// refreshScoresOnce 批量刷新一次在线 client 的 stab/serv 缓存分。
// 单轮失败仅打日志，不影响路由（旧缓存分继续生效）。
func (s *Server) refreshScoresOnce() {
	all := s.clients.Load().(map[string]map[string]*Client)
	// 去重收集在线 client（同一 client 可能注册多个模型）
	uniq := map[string]*Client{}
	for _, inner := range all {
		for id, c := range inner {
			uniq[id] = c
		}
	}
	if len(uniq) == 0 {
		return
	}
	ids := make([]string, 0, len(uniq))
	for id := range uniq {
		ids = append(ids, id)
	}

	statsMap, err := s.ClientStatsDB.GetStatsBatch(ids)
	if err != nil {
		log.Printf("score refresher: stats batch failed: %v", err)
		return
	}
	tokensMap, err := s.TokenUsageDB.GetTotalTokensByClientIDs(ids, time.Time{})
	if err != nil {
		log.Printf("score refresher: tokens batch failed: %v", err)
		return
	}

	for id, c := range uniq {
		var onlineSec, disconnects int64
		if st, ok := statsMap[id]; ok {
			onlineSec, disconnects = st.TotalOnlineSeconds, st.DisconnectCount
		}
		c.SetCachedScores(
			stabilityScore(onlineSec, disconnects),
			serviceScore(tokensMap[id], onlineSec),
		)
	}
}

// checkMembershipExpiry 检查会员到期，提前 7 天提醒用户。
// 分别检查消费者会员与贡献者会员。
func (s *Server) checkMembershipExpiry() {
	if s.NotificationDB == nil || s.UserDB == nil {
		return
	}
	users, _, err := s.UserDB.ListUsers(1, 1000)
	if err != nil {
		return
	}
	now := time.Now()
	for _, u := range users {
		// 消费者会员
		if u.Membership != "" && u.Membership != MembershipNormal && u.MembershipExpireAt != nil {
			daysLeft := int(u.MembershipExpireAt.Sub(now).Hours() / 24)
			if daysLeft >= 0 && daysLeft <= 7 {
				_ = s.NotificationDB.Create(
					u.ID,
					"membership_expire",
					"会员即将到期",
					fmt.Sprintf("您的消费者 %s 会员将于 %s 到期，剩余 %d 天，请及时续费。",
						u.Membership, u.MembershipExpireAt.Format("2006-01-02"), daysLeft),
				)
			}
		}
		// 贡献者会员
		if u.ContributorMembership != "" && u.ContributorMembership != MembershipNormal && u.ContributorMembershipExpireAt != nil {
			daysLeft := int(u.ContributorMembershipExpireAt.Sub(now).Hours() / 24)
			if daysLeft >= 0 && daysLeft <= 7 {
				_ = s.NotificationDB.Create(
					u.ID,
					"membership_expire",
					"会员即将到期",
					fmt.Sprintf("您的贡献者 %s 会员将于 %s 到期，剩余 %d 天，请及时续费。",
						u.ContributorMembership, u.ContributorMembershipExpireAt.Format("2006-01-02"), daysLeft),
				)
			}
		}
	}
}

// Predicate is a filter function used in the routing Predicate phase.
// It returns true if the client should be included in the eligible set for the given model.
type Predicate func(c *Client, model string) bool

// clientHealthy checks that the exact model is still available on the connection.
// 延迟阈值由环境变量 MAX_LATENCY（秒）控制，默认 30s；超过该阈值的 client 会被剔除，不参与算力调度。
func clientHealthy(c *Client, model string) bool {
	return clientOnline(c) && c.ModelSnapshot(model) != nil
}

func clientOnline(c *Client) bool {
	return c.IsOnline() && c.GetLatency() < ClientLatencyLimitMillis()
}

func ClientLatencyLimitMillis() int {
	maxLatencyMS := configs.Config.MaxLatency * 1000
	if maxLatencyMS <= 0 {
		maxLatencyMS = public.MAXLATENCE
	}
	return maxLatencyMS
}

// notifyLatencyExceeded 通知 client app：由于网络延迟过高，暂不采纳该用户的模型算力。
// 通过控制连接发送 LATENCY_EXCEEDED 消息，client 端（Go 客户端 → Python 桌面应用）据此提示用户。
func (s *Server) notifyLatencyExceeded(c *Client, model string) {
	message := public.WSMessage{
		Type: public.LATENCY_EXCEEDED,
		Content: map[string]interface{}{
			"model":   model,
			"latency": c.GetLatency(),
			"limit":   configs.Config.MaxLatency * 1000,
		},
	}
	if err := c.SendControl(message); err != nil {
		log.Printf("notify latency exceeded to client %s failed: %v", c.ID, err)
	}
}

func (p *ChatSelection) eligibleOffer(c *Client, model string) bool {
	m := c.ModelSnapshot(model)
	return validChatModel(m) && p.Cap.Allows(ChatPrice{m.IPPM, m.OPPM, m.CIPPM})
}

// The predicate is a hint for selection. ReserveClient enforces the limit at dispatch.
func (s *Server) connectionLimitEligible(c *Client, _ string) bool {
	if c == nil {
		return false
	}
	limit := s.effectiveMaxConnections(c)
	if limit <= 0 {
		return false // 无可用连接数，直接过滤
	}
	return c.GetActiveConnections() < int32(limit)
}

func (s *Server) effectiveMaxConnections(c *Client) int {
	if c == nil {
		return 0
	}
	return c.effectivePoolLimit(s.contributorPoolLimit(c, nil))
}

func (s *Server) contributorPoolLimit(c *Client, metrics *chatMetrics) int {
	membership := MembershipNormal
	if c.UserID != "" && s.UserDB != nil {
		membership = contributorMembership(metrics.query(s.UserDB.db), c.UserID)
		// A downgrade can reject this reservation. Re-rank all of this owner's
		// nodes with the fresh entitlement on the next scan.
		if metrics != nil && metrics.members != nil {
			metrics.members[c.UserID] = membership
		}
	}
	return GetMaxConnections(membership)
}

// ReserveClient rechecks the model and reserves a shared chat/embedding slot on the exact connection.
func (s *Server) ReserveClient(c *Client, model string) *public.Model {
	return s.reserveClient(c, model, nil, nil)
}

func (s *Server) ReserveEmbeddingClient(c *Client, model string) *public.Model {
	return s.reserveClient(c, model, nil, isEmbeddingInventoryModel)
}

func (s *Server) reserveClient(c *Client, model string, metrics *chatMetrics, accepts func(*public.Model) bool) *public.Model {
	if c == nil {
		return nil
	}
	entitlement := s.contributorPoolLimit(c, metrics)
	if metrics != nil && metrics.ctx != nil && metrics.ctx.Err() != nil {
		return nil
	}
	// Inventory must stay fixed, but tryReserve serializes slots per node.
	s.clientsMu.RLock()
	defer s.clientsMu.RUnlock()
	if s.GetClientByModel(model, c.ID) != c || !clientOnline(c) ||
		(configs.Config.LBCooldownEnabled && c.InCooldown()) {
		return nil
	}
	if m := c.ModelSnapshot(model); m != nil && (accepts == nil || accepts(m)) && c.tryReserve(entitlement) {
		return m
	}
	return nil
}

// LoadBalance selects a client for model+user using a Predicate → (Score) → Pick pipeline.
// userID is used to look up per-user price caps; pass an empty string to skip price filtering.
func (s *Server) LoadBalance(model, userID string) *Client {
	return s.LoadBalanceExcluding(model, userID, nil)
}

// LoadBalanceExcluding 与 LoadBalance 相同，但会排除 excludeIDs 中已失败的 client，
// 避免重试时反复 pick 到同一个失效 client。
func (s *Server) LoadBalanceExcluding(model, userID string, excludeIDs map[string]bool) *Client {
	return s.loadBalanceExcluding(model, userID, excludeIDs, 0, nil)
}

// LoadBalanceWithTolerance 在 LoadBalanceExcluding 基础上叠加容忍度 Predicate
// （MaxLatencyMs 延迟上限、MinStability 稳定性下限）。maxLatencyMs<=0 / minStability<=0 表示不限制。
func (s *Server) LoadBalanceWithTolerance(model, userID string, excludeIDs map[string]bool, maxLatencyMs int, minStability float64) *Client {
	return s.loadBalanceExcluding(model, userID, excludeIDs, 0, tolerancePredicates(maxLatencyMs, minStability))
}

// LoadBalanceBalanced 在 LoadBalanceExcluding 基础上叠加 perfScore 下限（LB_BALANCED_MIN_SCORE）
// 与容忍度 Predicate。无候选时返回 nil，调用方溢出到 Direct。
func (s *Server) LoadBalanceBalanced(model, userID string, excludeIDs map[string]bool, maxLatencyMs int, minStability float64) *Client {
	return s.loadBalanceExcluding(model, userID, excludeIDs, configs.Config.LBBalancedMinScore, tolerancePredicates(maxLatencyMs, minStability))
}

// tolerancePredicates 构造容忍度 Predicate 列表。
func tolerancePredicates(maxLatencyMs int, minStability float64) []Predicate {
	return []Predicate{maxLatencyPredicate(maxLatencyMs), minStabilityPredicate(minStability)}
}

// maxLatencyPredicate 过滤掉延迟超过 maxLatencyMs 的 client；maxLatencyMs<=0 不限制。
func maxLatencyPredicate(maxLatencyMs int) Predicate {
	return func(c *Client, model string) bool {
		if maxLatencyMs <= 0 {
			return true
		}
		return c.GetLatency() <= maxLatencyMs
	}
}

// minStabilityPredicate 过滤掉缓存稳定性分低于 minStability 的 client；minStability<=0 不限制。
// 未初始化（从未刷新过缓存分）时不做限制，避免新 client 被误杀。
func minStabilityPredicate(minStability float64) Predicate {
	return func(c *Client, model string) bool {
		if minStability <= 0 {
			return true
		}
		stab, _, ok := c.CachedScores()
		if !ok {
			return true
		}
		return stab >= minStability
	}
}

// loadBalanceExcluding 是 LoadBalance 系列的核心实现。
// minScore>0 时在 Predicate 阶段后按 perfScore 过滤（balanced 模式）；
// extraPredicates 为调用方追加的额外 Predicate（如容忍度）。
func (s *Server) loadBalanceExcluding(model, userID string, excludeIDs map[string]bool, minScore float64, extraPredicates []Predicate) *Client {
	return s.selectCommunity(s.cachedSelection(model, userID), excludeIDs, minScore, extraPredicates)
}

func (s *Server) selectCommunity(p ChatSelection, exclude map[string]bool, minScore float64, predicates []Predicate) *Client {
	eligible := s.eligibleClients(p, exclude, minScore, predicates)
	if len(eligible) == 0 {
		return nil
	}
	if n := configs.Config.LBHRWSubsetSize; n > 0 && len(eligible) > n {
		eligible = hrwSubset(p.UserID, eligible, n)
	}
	return s.pick(p.Model, eligible, p.metrics)
}

// eligibleClients 执行 LoadBalance 的 Predicate 阶段，返回合格 client 列表（不 pick）。
// 处理：排除、冷却隔离、健康检查（含死连接清理）、价格帽、连接上限、额外 Predicate。
func (s *Server) eligibleClients(p ChatSelection, excludeIDs map[string]bool, minScore float64, extraPredicates []Predicate) []*Client {
	model := p.Model

	// Load the immutable snapshot (lock-free).
	allClients := s.clients.Load().(map[string]map[string]*Client)
	snapshot := allClients[model]

	// Predicate phase.
	// Connection teardown and model updates remove entries from the registry.
	// Additional predicates (price, capacity, geo …) are applied to the survivors.
	var eligible []*Client
	for id, c := range snapshot {
		if excludeIDs != nil && excludeIDs[id] {
			continue
		}
		// P0 熔断冷却：冷却中的 client 暂时隔离，但不删除、不通知（冷却结束自动恢复）。
		if configs.Config.LBCooldownEnabled && c.InCooldown() {
			continue
		}
		if !clientHealthy(c, model) {
			if c.IsOnline() && c.GetLatency() >= configs.Config.MaxLatency*1000 {
				s.notifyLatencyExceeded(c, model)
			}
			continue
		}
		if !p.eligibleOffer(c, model) {
			continue
		}
		pass := true
		for _, pred := range extraPredicates {
			if !pred(c, model) {
				pass = false
				break
			}
		}
		if pass {
			eligible = append(eligible, c)
		}
	}

	eligible = p.metrics.available(s, eligible, minScore)
	if len(eligible) == 0 {
		// 调试日志：区分「模型没有任何众包 client 注册」与「有注册但全被过滤」
		registered := 0
		if snapshot != nil {
			registered = len(snapshot)
		}
		log.Printf("[lb] no eligible client for model=%s (registered=%d, all filtered by exclude/cooldown/health/price/capacity)", model, registered)
		return nil
	}
	return eligible
}

// clientPrice 返回 client 对指定模型的价格（未命中缓存输入/输出/命中缓存输入）。
func clientPrice(c *Client, model string) (ippm, oppm, cippm float64) {
	for _, m := range c.ModelsSnapshot() {
		if m.Name == model {
			return m.IPPM, m.OPPM, m.CIPPM
		}
	}
	return 0, 0, 0
}

// hrwSubset Rendezvous hashing：按 fnv1a64(userID+clientID) 取 top-n。
// 同一用户偏好子集稳定；client 上下线只影响其哈希邻域的用户（天然防抖）。
func hrwSubset(userID string, eligible []*Client, n int) []*Client {
	type hw struct {
		c *Client
		h uint64
	}
	hs := make([]hw, len(eligible))
	for i, c := range eligible {
		f := fnv.New64a()
		f.Write([]byte(userID))
		f.Write([]byte(c.ID))
		hs[i] = hw{c, f.Sum64()}
	}
	sort.Slice(hs, func(i, j int) bool { return hs[i].h > hs[j].h })
	out := make([]*Client, n)
	for i := 0; i < n; i++ {
		out[i] = hs[i].c
	}
	return out
}

// A tier-bound request can rank a mixed-price Personal pool twice: first to
// establish the price, then within that price. Reuse the same turn or lottery.
type chatNodeDraw struct {
	turn    *int
	samples map[*Client]float64
}

func (d *chatNodeDraw) sample(c *Client) float64 {
	if d == nil {
		return rand.Float64()
	}
	if d.samples == nil {
		d.samples = make(map[*Client]float64)
	}
	if v, ok := d.samples[c]; ok {
		return v
	}
	v := rand.Float64()
	d.samples[c] = v // nil is the final lottery, other keys are per-node jitter.
	return v
}

// pick selects one client from eligible using the configured load-balance algorithm.
func (s *Server) pick(model string, eligible []*Client, metrics *chatMetrics) *Client {
	return s.pickWithDraw(model, eligible, metrics, nil)
}

func (s *Server) pickRoundRobin(model string, eligible []*Client, preview bool, draw *chatNodeDraw) *Client {
	sort.Slice(eligible, func(i, j int) bool { return eligible[i].ID < eligible[j].ID })
	if draw != nil && draw.turn != nil {
		return eligible[*draw.turn%len(eligible)]
	}
	var index int
	if preview {
		s.clientRBMu.RLock()
		index = s.clientRoundRobinIndex[model] % len(eligible)
		s.clientRBMu.RUnlock()
	} else {
		s.clientRBMu.Lock()
		index = s.clientRoundRobinIndex[model] % len(eligible)
		s.clientRoundRobinIndex[model] = index + 1
		s.clientRBMu.Unlock()
	}
	if draw != nil {
		draw.turn = &index
	}
	return eligible[index]
}

func (s *Server) pickWithDraw(model string, eligible []*Client, metrics *chatMetrics, draw *chatNodeDraw) *Client {
	switch s.LoadBalanceAlgorithm {
	case "round-robin":
		return s.pickRoundRobin(model, eligible, false, draw)

	case "random":
		if draw != nil {
			return eligible[int(draw.sample(nil)*float64(len(eligible)))]
		}
		return eligible[rand.Intn(len(eligible))]

	case "min-conn":
		best := eligible[0]
		lowest := best.GetActiveConnections()
		for _, c := range eligible[1:] {
			active := c.GetActiveConnections()
			if active < lowest || (active == lowest && c.ID < best.ID) {
				best, lowest = c, active
			}
		}
		return best

	case "smart":
		return s.pickSmartWithDraw(model, eligible, metrics, draw)
	}
	log.Println("unknown load balance algorithm:", s.LoadBalanceAlgorithm)
	return nil
}

// ============ smart 两阶段负载均衡算法 ============

// smart 算法性能维度权重（阶段1，从 configs.Config 读取，可通过环境变量配置）。
// 注意：会员等级不再参与性能评分，而是作为阶段2的独立权重。
func (s *Server) smartWeights() (capacity, latency, failure, stability, service, bandwidth float64) {
	cfg := configs.Config
	capacity = cfg.LBWeightCapacity
	latency = cfg.LBWeightLatency
	failure = cfg.LBWeightFailure
	stability = cfg.LBWeightStability
	service = cfg.LBWeightService
	bandwidth = cfg.LBWeightBandwidth
	// 兜底：若权重未配置或和为 0，使用默认值
	if capacity+latency+failure+stability+service+bandwidth <= 0 {
		capacity, latency, failure, stability, service, bandwidth = 0.20, 0.20, 0.15, 0.10, 0.10, 0.25
	}
	return
}

// membershipWeights 返回阶段2的会员等级权重（normal/vip/svip，可配置）。
// 权重越高，该等级在候选 client 中被选中的概率越大。
// 默认 normal=1.0, vip=3.0, svip=8.0，体现充值价值：性能相近时 svip > vip > normal。
func (s *Server) membershipWeights() (normal, vip, svip float64) {
	cfg := configs.Config
	normal = cfg.LBWeightNormal
	vip = cfg.LBWeightVIP
	svip = cfg.LBWeightSVIP
	// 兜底：若未配置或全为 0，使用默认值
	if normal <= 0 && vip <= 0 && svip <= 0 {
		normal, vip, svip = 1.0, 3.0, 8.0
	}
	return
}

// membershipWeight 返回指定会员等级在阶段2的权重。
func (s *Server) membershipWeight(membership string) float64 {
	n, v, sv := s.membershipWeights()
	switch membership {
	case MembershipSVIP:
		return sv
	case MembershipVIP:
		return v
	default:
		return n
	}
}

// capacityScore 可用连接数分：可用连接数 / 上限，范围 [0,1]。
// 各等级连接池有限（normal=1, vip=5, svip=50），饱和时降权。
func capacityScore(maxConn int, activeConn int32) float64 {
	if maxConn <= 0 {
		return 0.0
	}
	avail := int32(maxConn) - activeConn
	if avail < 0 {
		avail = 0
	}
	return float64(avail) / float64(maxConn)
}

// latencyScore 延迟分：基于 MAXLATENCE 的绝对映射，延迟越低分越高
func latencyScore(latency int) float64 {
	if latency <= 0 {
		return 1.0
	}
	score := 1 - float64(latency)/float64(public.MAXLATENCE)
	if score < 0 {
		return 0
	}
	if score > 1 {
		return 1
	}
	return score
}

// failureScore 失败率分：1/(1+failures)，失败越多越低。
// 只要失败一次就会显著影响性能评分（0 失败=1.0，1 次失败=0.5）。
func failureScore(failures int32) float64 {
	return 1.0 / (1.0 + float64(failures))
}

// stabilityScore 在线稳定性分：平均在线时长 / 目标时长（1小时）
func stabilityScore(totalOnlineSec, disconnectCount int64) float64 {
	avgOnline := float64(totalOnlineSec) / float64(disconnectCount+1)
	score := avgOnline / float64(public.LB_TARGET_ONLINE_SEC)
	if score > 1 {
		return 1
	}
	if score < 0 {
		return 0
	}
	return score
}

// serviceScore 服务等级分：贡献token/小时 / 目标产能
func serviceScore(totalTokens, totalOnlineSec int64) float64 {
	if totalOnlineSec <= 0 {
		return 0
	}
	tokensPerHour := float64(totalTokens) / (float64(totalOnlineSec) / 3600.0)
	score := tokensPerHour / float64(public.LB_TARGET_TOKENS_PER_HOUR)
	if score > 1 {
		return 1
	}
	if score < 0 {
		return 0
	}
	return score
}

// bandwidthScore 上行带宽分：带宽 / 目标带宽，范围 [0,1]。
// 考虑 client 到 server 的上行带宽：带宽越高，能承载的并发输出越大，分越高。
func bandwidthScore(bandwidthMbps float64) float64 {
	if bandwidthMbps <= 0 {
		return 0
	}
	target := configs.Config.BandwidthTargetMbps
	if target <= 0 {
		target = 50
	}
	score := bandwidthMbps / target
	if score > 1 {
		return 1
	}
	if score < 0 {
		return 0
	}
	return score
}

// perfScore 计算单个 client 的性能综合评分（阶段1，不含会员等级）。
func (s *Server) perfScore(c *Client) float64 {
	var metrics chatMetrics
	metrics.loadMembers(s, []*Client{c})
	metrics.loadHistory(s, []*Client{c})
	return metrics.score(s, c)
}

func (s *Server) cachedPerfScore(c *Client, maxConn int) float64 {
	stab, serv, ok := c.CachedScores()
	if !ok {
		neutral := configs.Config.LBNeutralScore
		if neutral <= 0 || neutral > 1 {
			neutral = 0.5
		}
		stab, serv = neutral, neutral
	}
	return s.weightedPerfScore(c, maxConn, stab, serv)
}

func (s *Server) weightedPerfScore(c *Client, maxConn int, stabS, servS float64) float64 {
	wCap, wLat, wFail, wStab, wServ, wBw := s.smartWeights()

	// 上行带宽：client 上报值，未上报则用默认值
	bw := c.getBandwidth()
	if bw <= 0 {
		bw = configs.Config.ClientBandwidthMbps
	}

	return wCap*capacityScore(maxConn, c.GetActiveConnections()) +
		wLat*latencyScore(c.GetLatency()) +
		wFail*failureScore(c.GetFailures()) +
		wStab*stabS +
		wServ*servS +
		wBw*bandwidthScore(bw)
}

// communityQualityScore 计算众包 client 的质量分（cost 路由同价层竞争用）。
// 直接复用 perfScore（容量/延迟/失败/在线稳定性/服务能力/带宽，不含会员权重）。
func (s *Server) communityQualityScore(c *Client) float64 {
	return s.perfScore(c)
}

// directQualityScore 计算 Direct 后端的质量分（cost 路由同价层竞争用）。
// 使用与 perfScore 相同的权重与归一化函数：
//   - 容量 = capacityScore(MaxConns, Active)
//   - 延迟 = latencyScore(LatencyEMA)
//   - 失败 = failureScore(RecentFailures)
//   - 稳定性 = ReliabilityEMA（真实请求可靠性，未初始化=0.5 中性值）
//   - 服务能力与带宽按 Direct 的受管基线取 1
func (s *Server) directQualityScore(b *DirectBackend) float64 {
	wCap, wLat, wFail, wStab, wServ, wBw := s.smartWeights()
	maxc := b.MaxConns
	if maxc <= 0 {
		maxc = 1
	}
	return wCap*capacityScore(maxc, b.GetActive()) +
		wLat*latencyScore(int(b.GetLatencyEMA())) +
		wFail*failureScore(b.GetFailures()) +
		wStab*b.GetReliabilityEMA() +
		wServ*1.0 +
		wBw*1.0
}

// pickSmart 两阶段选择：
//
//	阶段1：对所有合格 client 计算性能综合评分（容量/延迟/失败率/稳定性/产能），
//	       选出性能评分最高的前 N 个作为候选（N = LBCandidateCount，默认=重试次数）。
//	阶段2：在候选 client 中，按会员等级权重（normal/vip/svip，可配置）加权随机选择。
//
// 这样保证：性能差的 client 不会进入候选；同一性能水平下，高等级会员获得更多流量，
// 但不会因为"无限连接"而垄断（SVIP 现在也是有限连接，饱和时性能评分会下降）。
func (s *Server) pickSmart(model string, eligible []*Client) *Client {
	return s.pickSmartWithMetrics(model, eligible, new(chatMetrics))
}

func (s *Server) pickSmartWithMetrics(model string, eligible []*Client, metrics *chatMetrics) *Client {
	return s.pickSmartWithDraw(model, eligible, metrics, nil)
}

func (s *Server) pickSmartWithDraw(model string, eligible []*Client, metrics *chatMetrics, draw *chatNodeDraw) *Client {
	if len(eligible) == 0 {
		return nil
	}
	if len(eligible) == 1 {
		return eligible[0]
	}
	metrics.loadMembers(s, eligible)
	metrics.loadHistory(s, eligible)
	jitter := configs.Config.LBJitter
	candidateCount := configs.Config.LBCandidateCount
	if candidateCount <= 0 {
		candidateCount = public.MAX_CHAT_RETRY
	}

	// 阶段1：性能评分 + 随机扰动，选出前 N 名候选
	type scored struct {
		c     *Client
		score float64
	}
	scoredClients := make([]scored, 0, len(eligible))
	for _, c := range eligible {
		score := metrics.score(s, c)
		score *= 1 + (draw.sample(c)*2-1)*jitter
		scoredClients = append(scoredClients, scored{c: c, score: score})
	}

	// 按性能评分降序排序；P2: perf 接近（ε=0.01）时实测 cache 命中率高者优先（仅 tiebreak，不进主权重）
	sort.Slice(scoredClients, func(i, j int) bool {
		di := scoredClients[i].score - scoredClients[j].score
		if math.Abs(di) < 0.01 {
			return scoredClients[i].c.GetCacheHitEMA() > scoredClients[j].c.GetCacheHitEMA()
		}
		return di > 0
	})

	// 取前 N 名候选
	n := candidateCount
	if n > len(scoredClients) {
		n = len(scoredClients)
	}
	candidates := scoredClients[:n]

	// 阶段2：在候选中按会员等级权重加权随机选择
	totalWeight := 0.0
	for _, sc := range candidates {
		totalWeight += s.membershipWeight(metrics.membership(sc.c))
	}
	if totalWeight <= 0 {
		return candidates[0].c
	}
	r := draw.sample(nil) * totalWeight
	for _, sc := range candidates {
		r -= s.membershipWeight(metrics.membership(sc.c))
		if r <= 0 {
			log.Printf("smart LB: model=%s selected=%s perf=%.4f (candidates=%d)", model, sc.c.ID, sc.score, len(candidates))
			return sc.c
		}
	}
	return candidates[len(candidates)-1].c
}

func (s *Server) TrackClient(client *Client) {
	s.clientsMu.Lock()
	if s.nodes == nil {
		s.nodes = make(map[string]*Client)
	}
	previous := s.nodes[client.ID]
	if previous != nil && previous != client {
		s.updateInventoryLocked(previous, previous.ModelsSnapshot(), nil)
	}
	s.nodes[client.ID] = client
	s.clientsMu.Unlock()
	if previous != nil && previous != client {
		previous.CloseControl()
	}
}

// PublishClient applies the pool target before making models eligible for dispatch.
func (s *Server) PublishClient(client *Client, models []*public.Model, bandwidth float64, limit *int) bool {
	s.clientsMu.Lock()
	defer s.clientsMu.Unlock()
	if s.nodes[client.ID] != client {
		return false
	}
	previous := client.ModelsSnapshot()
	client.UpdateNodeInfo(models, bandwidth, limit)
	client.MarkOnline()
	if models != nil {
		s.updateInventoryLocked(client, previous, models)
	}
	return true
}

func (s *Server) UntrackClient(client *Client) {
	s.clientsMu.Lock()
	defer s.clientsMu.Unlock()
	if s.nodes[client.ID] != client {
		return
	}
	delete(s.nodes, client.ID)
	s.updateInventoryLocked(client, client.ModelsSnapshot(), nil)
}

func (s *Server) SaveCurrentClient(client *Client) error {
	if s.ClientDB == nil {
		return nil
	}
	// Keep writes ordered across replacement without doing I/O under the routing lock.
	s.clientSaveMu.Lock()
	defer s.clientSaveMu.Unlock()
	s.clientsMu.Lock()
	current := s.nodes[client.ID] == client
	s.clientsMu.Unlock()
	if !current {
		return nil
	}
	return s.ClientDB.SaveClient(client)
}

func (s *Server) updateInventoryLocked(client *Client, previous, next []*public.Model) {
	oldMap, _ := s.clients.Load().(map[string]map[string]*Client)
	var updated map[string]map[string]*Client
	set := func(name string, include bool) {
		if updated == nil {
			updated = maps.Clone(oldMap)
			if updated == nil {
				updated = make(map[string]map[string]*Client)
			}
		}
		bucket := maps.Clone(oldMap[name])
		if include {
			if bucket == nil {
				bucket = make(map[string]*Client)
			}
			bucket[client.ID] = client
		} else {
			delete(bucket, client.ID)
		}
		if len(bucket) == 0 {
			delete(updated, name)
		} else {
			updated[name] = bucket
		}
	}
	names := make(map[string]bool, len(next))
	for _, model := range next {
		names[model.Name] = true
		if oldMap[model.Name][client.ID] != client {
			set(model.Name, true)
		}
	}
	for _, model := range previous {
		if !names[model.Name] && oldMap[model.Name][client.ID] == client {
			set(model.Name, false)
		}
	}
	if updated != nil {
		s.clients.Store(updated)
	}
}

// for model marketplace
func (s *Server) GetAllModels() []*MarketplaceModel {
	allClients, _ := s.clients.Load().(map[string]map[string]*Client)

	var marketplaceModels []*MarketplaceModel
	for modelName, clientMaps := range allClients {
		if len(clientMaps) == 0 {
			continue
		}

		model := &MarketplaceModel{
			Name:         modelName,
			Type:         "model",
			Size:         "unknown",
			ClientModels: make([]*ClientModel, 0, len(clientMaps)),
		}

		for _, client := range clientMaps {
			if m := client.ModelSnapshot(modelName); m != nil && clientOnline(client) {
				model.Size, model.Type, model.Quantization = m.Size, m.Type, m.Arch
				model.ClientModels = append(model.ClientModels, &ClientModel{Client: client, Model: m})
			}
		}
		if len(model.ClientModels) > 0 {
			marketplaceModels = append(marketplaceModels, model)
		}
	}
	// Direct-only models have no websocket Client, but must still be discoverable
	// by the marketplace alongside community-provided models.
	marketplaceByName := make(map[string]*MarketplaceModel, len(marketplaceModels))
	for _, model := range marketplaceModels {
		marketplaceByName[model.Name] = model
	}
	s.directBackendsMu.RLock()
	for modelName, backends := range s.directBackends {
		if len(backends) == 0 || marketplaceByName[modelName] != nil {
			continue
		}
		model := &MarketplaceModel{
			Name:         modelName,
			Type:         "model",
			Size:         "unknown",
			ClientModels: []*ClientModel{},
		}
		for _, backend := range backends {
			for _, backendModel := range backend.Models {
				if backendModel != nil && backendModel.Name == modelName {
					model.Type = backendModel.Type
					model.Size = backendModel.Size
					model.Quantization = backendModel.Arch
					break
				}
			}
		}
		marketplaceModels = append(marketplaceModels, model)
	}
	s.directBackendsMu.RUnlock()
	for _, model := range marketplaceModels {
		views := s.DirectBackendViews(model.Name)
		if len(views) == 0 {
			continue
		}
		summary := &DirectSupplySummary{Count: len(views)}
		for _, view := range views {
			if view.Healthy && !view.InCooldown {
				summary.Healthy++
			}
			if view.Priced {
				if !summary.Priced {
					summary.Input = [2]float64{view.IPPM, view.IPPM}
					summary.Output = [2]float64{view.OPPM, view.OPPM}
					summary.Cached = [2]float64{view.CIPPM, view.CIPPM}
				} else {
					summary.Input = [2]float64{math.Min(summary.Input[0], view.IPPM), math.Max(summary.Input[1], view.IPPM)}
					summary.Output = [2]float64{math.Min(summary.Output[0], view.OPPM), math.Max(summary.Output[1], view.OPPM)}
					summary.Cached = [2]float64{math.Min(summary.Cached[0], view.CIPPM), math.Max(summary.Cached[1], view.CIPPM)}
				}
				summary.Priced = true
			}
		}
		model.Direct = summary
	}
	return marketplaceModels
}

func (s *Server) DirectBackendViews(model string) []DirectBackendView {
	s.directBackendsMu.RLock()
	backends := append([]*DirectBackend(nil), s.directBackends[model]...)
	s.directBackendsMu.RUnlock()
	views := make([]DirectBackendView, 0, len(backends))
	for _, backend := range backends {
		quote, formats, priced := backend.modelOffer(model)
		maxConns := backend.MaxConns
		if maxConns <= 0 {
			maxConns = 1
		}
		views = append(views, DirectBackendView{
			ID: backend.ID, Name: backend.Name, Format: formats[0], Formats: formats, Priority: backend.Priority,
			IPPM: quote.IPPM, OPPM: quote.OPPM, CIPPM: quote.CIPPM, Priced: priced,
			Healthy: backend.IsHealthy(), InCooldown: backend.InCooldown(), ActiveConns: backend.GetActive(), MaxConns: maxConns,
			HealthLatencyMs: backend.GetLatencyEMA(), TTFTMs: math.Float64frombits(atomic.LoadUint64(&backend.TTFTEMA)),
			ResponseLatencyMs: math.Float64frombits(atomic.LoadUint64(&backend.ResponseEMA)),
			ReliabilityEMA:    backend.GetReliabilityEMA(), CacheHitEMA: backend.GetCacheHitEMA(), RecentFailures: backend.GetFailures(),
		})
	}
	return views
}

// for openAI api compatibility
func (s *Server) GetModels() map[string]interface{} {
	allClients, _ := s.clients.Load().(map[string]map[string]*Client)

	community := make(map[string]bool)
	for modelName, clientMaps := range allClients {
		for _, client := range clientMaps {
			if clientHealthy(client, modelName) {
				community[modelName] = true
				break
			}
		}
	}

	// P1-M2: tiers 暴露——每个模型标注供给层级 ["direct","community"]。
	directSet := s.DirectModelSet()
	modelSet := make(map[string]bool, len(community)+len(directSet))
	for modelName := range community {
		modelSet[modelName] = true
	}
	for modelName := range directSet {
		modelSet[modelName] = true
	}
	resultModels := make([]map[string]interface{}, 0, len(modelSet))
	for modelName := range modelSet {
		tiers := []string{"community"}
		if directSet[modelName] {
			tiers = []string{"direct"}
			if community[modelName] {
				tiers = append(tiers, "community")
			}
		}
		resultModels = append(resultModels, map[string]interface{}{
			"id":       modelName,
			"object":   "model",
			"owned_by": "star-fire",
			"created":  time.Now().Unix(),
			"root":     "",
			"permission": []openai.Permission{
				{
					ID:                 modelName + "-permission",
					Object:             "permission",
					AllowCreateEngine:  true,
					AllowSampling:      true,
					AllowLogprobs:      true,
					AllowSearchIndices: false,
					AllowView:          true,
				},
			},
			"tiers": tiers,
		})
	}
	result := make(map[string]interface{})
	result["data"] = resultModels
	result["object"] = "list"
	return result
}

// SaveReasoning 合并保存某会话的 reasoning_content（tool_call_id → text）。
func (s *Server) SaveReasoning(convKey string, m map[string]string) {
	if convKey == "" || len(m) == 0 {
		return
	}
	s.reasoningMu.Lock()
	defer s.reasoningMu.Unlock()
	if s.reasoning == nil {
		s.reasoning = make(map[string]map[string]string)
	}
	slot, ok := s.reasoning[convKey]
	if !ok {
		slot = make(map[string]string)
		s.reasoning[convKey] = slot
	}
	for k, v := range m {
		if v != "" {
			slot[k] = v
		}
	}
}

// GetReasoning 返回某会话已保存的 reasoning_content（副本），未命中返回 nil。
func (s *Server) GetReasoning(convKey string) map[string]string {
	if convKey == "" {
		return nil
	}
	s.reasoningMu.RLock()
	defer s.reasoningMu.RUnlock()
	slot, ok := s.reasoning[convKey]
	if !ok {
		return nil
	}
	out := make(map[string]string, len(slot))
	for k, v := range slot {
		out[k] = v
	}
	return out
}

func (s *Server) GetClientByModel(model, clientID string) *Client {
	loaded := s.clients.Load()
	if loaded == nil {
		return nil
	}
	allClients, ok := loaded.(map[string]map[string]*Client)
	if !ok {
		return nil
	}
	modelClients := allClients[model]
	if modelClients == nil {
		return nil
	}
	return modelClients[clientID]
}

// LoadDirectBackends 从 DB 载入 enabled 后端到内存注册表（启动时/CLI 变更后调用）。
func (s *Server) LoadDirectBackends() error {
	if s.DirectBackendDB == nil {
		return nil
	}
	all, err := s.DirectBackendDB.List()
	if err != nil {
		return err
	}
	// Keep runtime counters and health state when replacing DB-backed objects.
	// A refresh must not reset an in-flight load or clear a failure cooldown.
	s.directBackendsMu.Lock()
	defer s.directBackendsMu.Unlock()
	if s.directPools == nil {
		s.directPools = make(map[string]*int32)
	}
	previous := make(map[string]*DirectBackend)
	for _, backends := range s.directBackends {
		for _, backend := range backends {
			previous[backend.ID] = backend
		}
	}

	m := map[string][]*DirectBackend{}
	for _, b := range all {
		if !b.Enabled {
			continue
		}
		if s.directPools[b.ID] == nil {
			s.directPools[b.ID] = new(int32)
		}
		b.activePool = s.directPools[b.ID]
		if old := previous[b.ID]; old != nil {
			atomic.StoreInt32(&b.RecentFailures, old.GetFailures())
			atomic.StoreInt64(&b.CooldownUntil, atomic.LoadInt64(&old.CooldownUntil))
			atomic.StoreUint64(&b.LatencyEMA, atomic.LoadUint64(&old.LatencyEMA))
			atomic.StoreInt32(&b.Healthy, atomic.LoadInt32(&old.Healthy))
			if b.BaseURL == old.BaseURL && b.APIKey == old.APIKey {
				b.affinityGeneration = old.affinityGeneration
				b.cachePool = old.cacheCounter()
			}
			atomic.StoreUint64(&b.ReliabilityEMA, atomic.LoadUint64(&old.ReliabilityEMA))
			atomic.StoreUint64(&b.TTFTEMA, atomic.LoadUint64(&old.TTFTEMA))
			atomic.StoreUint64(&b.ResponseEMA, atomic.LoadUint64(&old.ResponseEMA))
		} else {
			b.SetHealthy(true) // 初始乐观，健康检查会纠正
		}
		if b.affinityGeneration == "" {
			b.affinityGeneration = uuid.NewString()
			b.cachePool = new(cacheHitEMA)
		}
		for _, mod := range b.Models {
			if mod == nil || mod.Name == "" {
				continue
			}
			m[mod.Name] = append(m[mod.Name], b)
		}
	}
	s.directBackends = m
	for id, count := range s.directPools {
		if _, present := previous[id]; !present && atomic.LoadInt32(count) == 0 {
			// Keep new/live IDs. Retired pools survive until their last request releases.
			live := false
			for _, b := range all {
				if b.ID == id && b.Enabled {
					live = true
					break
				}
			}
			if !live {
				delete(s.directPools, id)
			}
		}
	}
	log.Printf("direct backends loaded: %d model buckets", len(m))
	return nil
}

// runDirectBackendRefresher reloads database changes so CLI backend updates take effect without a restart.
func (s *Server) runDirectBackendRefresher() {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for range ticker.C {
		if err := s.LoadDirectBackends(); err != nil {
			log.Printf("refresh direct backends failed: %v", err)
		}
	}
}

// HasDirectSupply 返回指定模型是否有 Direct 供给（用于 tiers 暴露）。
func (s *Server) HasDirectSupply(model string) bool {
	s.directBackendsMu.RLock()
	defer s.directBackendsMu.RUnlock()
	return len(s.directBackends[model]) > 0
}

// HasModel 判断模型是否被网关已知（存在于众包 client 注册表或 Direct 后端注册表）。
// 仅用于区分「模型不存在」(404) 与「模型存在但当前无可用供给」(503)：
// 只要模型名在任一注册表出现（无论当前是否 online/健康），即视为已知。
func (s *Server) HasModel(model string) bool {
	allClients, _ := s.clients.Load().(map[string]map[string]*Client)
	if m, ok := allClients[model]; ok && len(m) > 0 {
		return true
	}
	s.directBackendsMu.RLock()
	defer s.directBackendsMu.RUnlock()
	return len(s.directBackends[model]) > 0
}

// DirectModelSet 返回所有有 Direct 供给的模型名集合。
func (s *Server) DirectModelSet() map[string]bool {
	s.directBackendsMu.RLock()
	defer s.directBackendsMu.RUnlock()
	set := make(map[string]bool, len(s.directBackends))
	for m := range s.directBackends {
		set[m] = true
	}
	return set
}

// PickDirect 选择固定后端。exclude 的 key 格式与 failedClients 一致："direct:"+ID。
// 过滤：Enabled(已在载入时过滤)、IsHealthy、非冷却、Active<MaxConns、有该模型价格、价格帽。
// 选择：Priority 最小层 → 层内 Active/MaxConns 最低。
func (s *Server) PickDirect(model, userID string, exclude map[string]bool) *DirectBackend {
	return s.pickDirect(s.cachedSelection(model, userID), exclude)
}

func (s *Server) pickDirect(p ChatSelection, exclude map[string]bool) *DirectBackend {
	model := p.Model
	s.directBackendsMu.RLock()
	list := s.directBackends[model]
	s.directBackendsMu.RUnlock()

	var best *DirectBackend
	bestPrio := int(^uint(0) >> 1) // maxint
	bestLoad := math.Inf(1)
	// 调试日志：记录每个候选被过滤的具体原因（此前过滤完全静默，503 无法归因）
	var reasons []string
	for _, b := range list {
		switch {
		case exclude["direct:"+b.ID]:
			reasons = append(reasons, b.ID+":excluded-by-retry")
			continue
		case !b.IsHealthy():
			reasons = append(reasons, b.ID+":unhealthy")
			continue
		case b.InCooldown():
			reasons = append(reasons, fmt.Sprintf("%s:cooldown-until-%s(failures=%d)",
				b.ID, time.Unix(0, atomic.LoadInt64(&b.CooldownUntil)).Format("15:04:05"), b.GetFailures()))
			continue
		}
		maxc := b.MaxConns
		if maxc <= 0 {
			maxc = 1
		}
		if int(b.GetActive()) >= maxc {
			reasons = append(reasons, fmt.Sprintf("%s:at-capacity(%d/%d)", b.ID, b.GetActive(), maxc))
			continue
		}
		quote, _, ok := b.modelOffer(model)
		if !ok {
			reasons = append(reasons, b.ID+":no-price-for-model")
			continue
		}
		if !p.Cap.Allows(quote) {
			reasons = append(reasons, fmt.Sprintf("%s:price-exceeds-cap(%.2f/%.2f/%.2f>cap)", b.ID, quote.IPPM, quote.OPPM, quote.CIPPM))
			continue
		}
		if !directLatencyPredicate(p.MaxLatency, p.Stream)(b) {
			reasons = append(reasons, b.ID+":latency-exceeds-cap")
			continue
		}
		load := float64(b.GetActive()) / float64(maxc)
		if b.Priority < bestPrio || (b.Priority == bestPrio && load < bestLoad) {
			best, bestPrio, bestLoad = b, b.Priority, load
		}
	}
	if best == nil && len(list) > 0 {
		log.Printf("[pick-direct] model=%s: all %d direct backend(s) filtered: %s", model, len(list), strings.Join(reasons, "; "))
	}
	return best
}

const chatPriceTolerance = 1e-9

// costPrice 使用输入和输出报价分层。缓存价帽单独校验，亲和与实测命中率不能跨层。
func costPrice(ippm, oppm float64) float64 {
	return ippm*0.7 + oppm*0.3
}

// PickCheapest 按单价升序选择最便宜的供给（cost 路由）。
// 把众包 client 与 Direct 后端合并，按近似单价分层（容差 1e-9）。
// 层内可靠性竞争（强制规则）：只有一类候选直接选择该类；两类都有时默认选 Direct，
// 仅当 communityQualityScore(bestCommunity) >= directQualityScore(bestDirect) 时选个人算力。
// 返回 (client, backend)，二者至多一个非 nil。
// 溢出到次价层由调用方通过 exclude 控制（failedClients 记录已失败的 key）。
// 注意：本方法只返回"当前最低价层"的候选；若该层无可用候选返回 nil,nil。
func (s *Server) PickCheapest(model, userID string, exclude map[string]bool) (*Client, *DirectBackend) {
	p := s.cachedSelection(model, userID)
	p.Direct = true
	return s.pickCheapest(p, exclude, nil)
}

func (s *Server) pickCheapest(p ChatSelection, exclude map[string]bool, affinity *Client) (*Client, *DirectBackend) {
	model := p.Model
	clients := s.eligibleClients(p, exclude, 0, tolerancePredicates(p.MaxLatency, p.MinStability))
	var directList []*DirectBackend
	if p.Direct {
		s.directBackendsMu.RLock()
		directList = s.directBackends[model]
		s.directBackendsMu.RUnlock()
	}
	type cand struct {
		price float64
		c     *Client
		b     *DirectBackend
	}
	var cands []cand
	for _, c := range clients {
		ippm, oppm, _ := clientPrice(c, model)
		cands = append(cands, cand{price: costPrice(ippm, oppm), c: c})
	}
	for _, b := range directList {
		if exclude["direct:"+b.ID] || !b.IsHealthy() || b.InCooldown() {
			continue
		}
		maxc := b.MaxConns
		if maxc <= 0 {
			maxc = 1
		}
		if int(b.GetActive()) >= maxc {
			continue
		}
		quote, _, ok := b.modelOffer(model)
		if !ok || !p.Cap.Allows(quote) || !directLatencyPredicate(p.MaxLatency, p.Stream)(b) {
			continue
		}
		cands = append(cands, cand{price: costPrice(quote.IPPM, quote.OPPM), b: b})
	}
	if len(cands) == 0 {
		return nil, nil
	}
	sort.Slice(cands, func(i, j int) bool { return cands[i].price < cands[j].price })

	// 取最低价层（容差 1e-9）
	minPrice := cands[0].price
	var layer []cand
	for _, cd := range cands {
		if cd.price-minPrice <= chatPriceTolerance {
			layer = append(layer, cd)
		} else {
			break
		}
	}

	// 层内：同价层内的可靠性竞争（强制规则）。
	// 先取 bestDirect 与 bestCommunity；若只有一类候选直接选择该类；
	// 两类都有时默认选 Direct，仅当 communityQualityScore >= directQualityScore 时选个人算力。
	var layerClients []*Client
	var layerBackends []*DirectBackend
	for _, cd := range layer {
		if cd.c != nil {
			layerClients = append(layerClients, cd.c)
		} else {
			layerBackends = append(layerBackends, cd.b)
		}
	}

	// 只有 Direct：按负载率最低
	if len(layerClients) == 0 {
		var best *DirectBackend
		bestLoad := math.Inf(1)
		for _, b := range layerBackends {
			maxc := b.MaxConns
			if maxc <= 0 {
				maxc = 1
			}
			load := float64(b.GetActive()) / float64(maxc)
			if load < bestLoad {
				best, bestLoad = b, load
			}
		}
		return nil, best
	}

	for _, c := range layerClients {
		if c == affinity {
			return c, nil
		}
	}
	if len(layerBackends) == 0 {
		return s.pickSmartWithMetrics(model, layerClients, p.metrics), nil
	}

	p.metrics.loadHistory(s, layerClients)
	// 两类都有：同价层可靠性竞争。
	// bestCommunity 取众包中质量分最高者（不经过会员加权随机，避免低分节点偶然越过 Direct）。
	var bestCommunity *Client
	bestCommunityScore := -1.0
	for _, c := range layerClients {
		if sc := p.metrics.score(s, c); sc > bestCommunityScore {
			bestCommunity, bestCommunityScore = c, sc
		}
	}
	// bestDirect 取负载率最低者
	var bestDirect *DirectBackend
	bestLoad := math.Inf(1)
	for _, b := range layerBackends {
		maxc := b.MaxConns
		if maxc <= 0 {
			maxc = 1
		}
		load := float64(b.GetActive()) / float64(maxc)
		if load < bestLoad {
			bestDirect, bestLoad = b, load
		}
	}
	// 默认 Direct 优先；仅当个人质量分 >= Direct 质量分时选个人（等分个人胜出）。
	if bestCommunityScore >= s.directQualityScore(bestDirect) {
		return bestCommunity, nil
	}
	return nil, bestDirect
}

// runDirectHealthCheck 每 30s GET {BaseURL}/models（Bearer APIKey），5s 超时。
// 成功：SetHealthy(true) + SetLatencyEMA(rtt)；失败：SetHealthy(false)。
// 连续 3 次失败打 WARN 日志（一次性，不刷屏）。
func (s *Server) runDirectHealthCheck() {
	const interval = 30 * time.Second
	const timeout = 5 * time.Second
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	s.directHealthCheckOnce(timeout)
	for range ticker.C {
		s.directHealthCheckOnce(timeout)
	}
}

func (s *Server) directHealthCheckOnce(timeout time.Duration) {
	s.directBackendsMu.RLock()
	seen := map[string]*DirectBackend{}
	for _, list := range s.directBackends {
		for _, b := range list {
			seen[b.ID] = b
		}
	}
	s.directBackendsMu.RUnlock()

	for _, b := range seen {
		url := strings.TrimRight(b.BaseURL, "/") + "/models"
		req, err := http.NewRequest(http.MethodGet, url, nil)
		if err != nil {
			log.Printf("[health] direct %s: build request error: %v → unhealthy", b.ID, err)
			b.SetHealthy(false)
			continue
		}
		b.SetAuth(req.Header, b.ChatFormats()[0])
		client := &http.Client{Timeout: timeout, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
		start := time.Now()
		resp, err := client.Do(req)
		if err != nil {
			// 调试日志：健康检查失败此前完全静默（远端 503 排障的关键观测点）
			log.Printf("[health] direct %s: GET %s failed in %dms: %v → unhealthy", b.ID, url, time.Since(start).Milliseconds(), err)
			b.SetHealthy(false)
			continue
		}
		resp.Body.Close()
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			if !b.IsHealthy() {
				log.Printf("[health] direct %s: RECOVERED, GET %s → %d in %dms", b.ID, url, resp.StatusCode, time.Since(start).Milliseconds())
			}
			b.SetHealthy(true)
			b.SetLatencyEMA(float64(time.Since(start).Milliseconds()))
			b.ResetFailures()
		} else {
			log.Printf("[health] direct %s: GET %s → status %d in %dms → unhealthy", b.ID, url, resp.StatusCode, time.Since(start).Milliseconds())
			b.SetHealthy(false)
		}
	}
}

// GetClientByID finds the current published node for usage feedback.
func (s *Server) GetClientByID(clientID string) *Client {
	if clientID == "" {
		return nil
	}
	allClients, _ := s.clients.Load().(map[string]map[string]*Client)
	for _, modelClients := range allClients {
		if c, ok := modelClients[clientID]; ok {
			return c
		}
	}
	return nil
}

// ResolveAffinity 校验亲和目标是否当前可用。返回 nil 表示不可用（调用方 MarkLease）。
// 校验链：在线健康 + 非冷却 + 价格帽 + 软限流（Active < rate × effectiveMax）。
// Direct 亲和由 PickDirect 天然处理（无状态 HTTP，粘性收益小，M1 先跳过）→ 返回 nil。
func (s *Server) ResolveAffinity(entry AffinityEntry, model, userID string) *Client {
	return s.ResolveChatAffinity(entry, s.cachedSelection(model, userID))
}

func (s *Server) ResolveChatAffinity(entry AffinityEntry, p ChatSelection) *Client {
	model := p.Model
	if entry.IsDirect {
		return nil
	}
	loaded := s.clients.Load()
	if loaded == nil {
		return nil
	}
	all, ok := loaded.(map[string]map[string]*Client)
	if !ok {
		return nil
	}
	modelClients := all[model]
	if modelClients == nil {
		return nil
	}
	c := modelClients[entry.ClientID]
	if c == nil {
		return nil
	}
	if configs.Config.LBCooldownEnabled && c.InCooldown() {
		return nil
	}
	if !clientHealthy(c, model) || !p.withinTolerance(c) {
		return nil
	}
	if !p.eligibleOffer(c, model) {
		return nil
	}
	// 软限流：粘性请求不把 client 顶满
	rate := configs.Config.AffinitySoftLimitRate
	if rate <= 0 || rate > 1 {
		rate = 0.9
	}
	if p.metrics == nil {
		p.metrics = new(chatMetrics)
	}
	p.metrics.loadMembers(s, []*Client{c})
	limit := int32(float64(p.metrics.limit(c)) * rate)
	if limit < 1 {
		limit = 1
	}
	if c.GetActiveConnections() >= limit {
		return nil
	}
	return c
}

// GetUserClientConnections 汇总某用户所有在线 client 的当前连接数。
// 返回 (总连接数, 在线client数)。
func (s *Server) GetUserClientConnections(userID string) (int32, int) {
	if userID == "" {
		return 0, 0
	}
	allClients := s.clients.Load().(map[string]map[string]*Client)
	seen := make(map[string]bool)
	var total int32
	var count int
	for _, modelClients := range allClients {
		for _, c := range modelClients {
			if c.UserID == userID && !seen[c.ID] && c.IsOnline() {
				seen[c.ID] = true
				total += c.GetActiveConnections()
				count++
			}
		}
	}
	return total, count
}

// UserModelInfo represents a model provided by the current user with its price info.
type UserModelInfo struct {
	ModelName string  `json:"model_name"`
	Engine    string  `json:"engine"`
	IPPM      float64 `json:"ippm"`
	OPPM      float64 `json:"oppm"`
	CIPPM     float64 `json:"cippm"`
	ClientID  string  `json:"client_id"`
	ClientIP  string  `json:"client_ip"`
	Online    bool    `json:"online"`
}

// GetUserModels returns all models provided by a specific user's connected clients.
func (s *Server) GetUserModels(userID string) []*UserModelInfo {
	allClients := s.clients.Load().(map[string]map[string]*Client)

	seen := make(map[string]bool) // clientID+modelName dedup
	var result []*UserModelInfo
	for modelName, clients := range allClients {
		for _, client := range clients {
			if client.UserID != userID {
				continue
			}
			for _, m := range client.ModelsSnapshot() {
				if m.Name != modelName {
					continue
				}
				key := client.ID + "|" + modelName
				if seen[key] {
					continue
				}
				seen[key] = true
				result = append(result, &UserModelInfo{
					ModelName: modelName,
					Engine:    m.Engine,
					IPPM:      m.IPPM,
					OPPM:      m.OPPM,
					CIPPM:     m.CIPPM,
					ClientID:  client.ID,
					ClientIP:  client.IP,
					Online:    clientOnline(client),
				})
			}
		}
	}
	return result
}

// UpdateModelPrice updates IPPM/OPPM/CIPPM for a model across all of a user's clients.
func (s *Server) UpdateModelPrice(userID, modelName string, ippm, oppm, cippm float64) (int, error) {
	update := public.ModelPriceUpdate{Model: modelName, IPPM: ippm, OPPM: oppm, CIPPM: cippm}
	s.clientsMu.Lock()
	registry, _ := s.clients.Load().(map[string]map[string]*Client)
	targets := make(map[*Client]*public.Model)
	for _, client := range registry[modelName] {
		if client.UserID == userID {
			if before := client.prepareModelPrice(update); before != nil {
				targets[client] = before
			}
		}
	}
	s.clientsMu.Unlock()
	if len(targets) == 0 {
		return 0, fmt.Errorf("no client found for model %s", modelName)
	}

	// A slow peer must not delay publication to the owner's other nodes.
	results := make(chan *Client, len(targets))
	for client, before := range targets {
		go func() {
			if err := client.pushModelPrice(update, before); err != nil {
				log.Printf("push model price update to client %s failed: %v", client.ID, err)
				if len(before.Routes) != 0 {
					results <- nil
					return
				}
			}
			results <- client
		}()
	}
	updated := 0
	for range targets {
		client := <-results
		if client == nil || s.GetClientByModel(modelName, client.ID) != client {
			continue
		}
		updated++
		if err := s.SaveCurrentClient(client); err != nil {
			log.Printf("save client %s price to db failed: %v", client.ID, err)
		}
	}
	if updated == 0 {
		return 0, fmt.Errorf("no client confirmed price for model %s", modelName)
	}
	return updated, nil
}

func (s *Server) GetTrends(startDate, endDate string) []*Trend {
	if startDate == "" || endDate == "" {
		// use today 00:00:00 as start date today 23:59:59 as end date
		startDate = time.Now().Format("2006-01-02")
		endDate = time.Now().AddDate(0, 0, 1).Format("2006-01-02")
	}
	trends, err := s.TrendDB.GetTrendsByTimeRange(startDate, endDate)
	if err != nil {
		log.Printf("get trends failed: %v", err)
		return nil
	}
	return trends
}

func (s *Server) GetTrendsWithPagination(startDate, endDate string, page, size int) *TrendsResponse {
	if startDate == "" || endDate == "" {
		// use today 00:00:00 as start date today 23:59:59 as end date
		startDate = time.Now().Format("2006-01-02")
		endDate = time.Now().AddDate(0, 0, 1).Format("2006-01-02")
	}

	// 设置默认分页参数
	if page <= 0 {
		page = 1
	}
	if size <= 0 {
		size = 10
	}

	// add timeout context to prevent long-running queries from locking the db
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	trends, total, err := s.TrendDB.GetTrendsByTimeRangeWithPaginationCtx(ctx, startDate, endDate, page, size)
	if err != nil {
		log.Printf("get trends with pagination failed: %v", err)
		return &TrendsResponse{
			Data:       []*Trend{},
			Total:      0,
			Page:       page,
			Size:       size,
			TotalPages: 0,
		}
	}

	// 计算总页数
	totalPages := int((total + int64(size) - 1) / int64(size))

	return &TrendsResponse{
		Data:       trends,
		Total:      total,
		Page:       page,
		Size:       size,
		TotalPages: totalPages,
	}
}

func (s *Server) LoadBalanceEmbedding(model, userID string, exclude map[string]bool) *Client {
	// Resolve price cap for this user+model.
	maxIPPM, maxOPPM := math.MaxFloat64, math.MaxFloat64
	if s.UserPriceCapDB != nil && userID != "" {
		maxIPPM, maxOPPM, _ = s.UserPriceCapDB.GetPriceCap(userID, model)
	}

	allClients, _ := s.clients.Load().(map[string]map[string]*Client)
	var availableClients []*Client
	for _, client := range allClients[model] {
		if exclude[client.ID] || !clientOnline(client) ||
			(configs.Config.LBCooldownEnabled && client.InCooldown()) || !s.connectionLimitEligible(client, model) {
			continue
		}
		if m := client.ModelSnapshot(model); isEmbeddingInventoryModel(m) && m.IPPM <= maxIPPM && m.OPPM <= maxOPPM {
			availableClients = append(availableClients, client)
		}
	}
	if len(availableClients) == 0 {
		return nil
	}
	return availableClients[rand.Intn(len(availableClients))]
}

func isEmbeddingInventoryModel(model *public.Model) bool {
	if model == nil {
		return false
	}
	if kind := strings.TrimSpace(model.Type); kind != "" {
		return strings.EqualFold(kind, "embedding")
	}
	return isEmbeddingModelName(model.Name)
}

// isEmbeddingModelName 检查模型名称是否为embedding模型
func isEmbeddingModelName(modelName string) bool {
	embeddingModels := []string{
		// OpenAI embedding models
		"text-embedding-ada-002",
		"text-embedding-3-small",
		"text-embedding-3-large",
		"text-similarity-davinci-001",
		"text-similarity-curie-001",
		"text-similarity-babbage-001",
		"text-similarity-ada-001",

		// BGE (BAAI General Embedding) models
		"bge-large-en",
		"bge-base-en",
		"bge-small-en",
		"bge-large-zh",
		"bge-base-zh",
		"bge-small-zh",
		"bge-large-en-v1.5",
		"bge-base-en-v1.5",
		"bge-small-en-v1.5",
		"bge-large-zh-v1.5",
		"bge-base-zh-v1.5",
		"bge-small-zh-v1.5",
		"bge-m3",
		"bge-multilingual-gemma2",
		"bge-reranker-large",
		"bge-reranker-base",
		"bge-reranker-v2-m3",
		"bge-reranker-v2-gemma",

		// BGE model variations with different naming patterns
		"BAAI/bge-large-en",
		"BAAI/bge-base-en",
		"BAAI/bge-small-en",
		"BAAI/bge-large-zh",
		"BAAI/bge-base-zh",
		"BAAI/bge-small-zh",
		"BAAI/bge-large-en-v1.5",
		"BAAI/bge-base-en-v1.5",
		"BAAI/bge-small-en-v1.5",
		"BAAI/bge-large-zh-v1.5",
		"BAAI/bge-base-zh-v1.5",
		"BAAI/bge-small-zh-v1.5",
		"BAAI/bge-m3",
		"BAAI/bge-multilingual-gemma2",
		"BAAI/bge-reranker-large",
		"BAAI/bge-reranker-base",
		"BAAI/bge-reranker-v2-m3",
		"BAAI/bge-reranker-v2-gemma",
	}

	// 精确匹配
	for _, embeddingModel := range embeddingModels {
		if modelName == embeddingModel {
			return true
		}
	}

	// 关键词匹配（增加BGE相关关键词）
	embeddingKeywords := []string{"embed", "similarity", "bge", "reranker"}
	modelLower := strings.ToLower(modelName)
	if public.IsSearchEmbedding(modelLower) {
		return true
	}
	for _, keyword := range embeddingKeywords {
		if strings.Contains(modelLower, keyword) {
			return true
		}
	}

	// BGE模型的特殊模式匹配
	if strings.Contains(modelLower, "bge-") ||
		strings.Contains(modelLower, "baai/bge") ||
		strings.Contains(modelLower, "bge_") {
		return true
	}

	return false
}
