package models

import (
	"encoding/json"
	"fmt"
	"log"
	"math"
	"net/http"
	"sync/atomic"
	"time"

	configs "star-fire/config"
	"star-fire/pkg/public"

	"gorm.io/gorm"
)

// DirectBackend 固定后端（平台直连的模型供给：自建 vLLM 集群 / 合作方 OpenAI 兼容 API）。
// 与 Client（众包）不同，Direct 走 HTTP 直连，无 WS 隧道，可水平扩展作为主力供给。
type DirectBackend struct {
	ID         string    `json:"id" gorm:"primaryKey;size:64"`
	Name       string    `json:"name" gorm:"size:128"`
	BaseURL    string    `json:"base_url" gorm:"size:256"` // e.g. http://vllm-1:8000/v1（不含尾斜杠）
	APIKey     string    `json:"-" gorm:"size:256"`        // 出站鉴权，日志必须脱敏
	Format     string    `json:"format" gorm:"size:32"`
	Formats    []string  `json:"formats,omitempty" gorm:"type:text;serializer:json"`
	Enabled    bool      `json:"enabled"`
	MaxConns   int       `json:"max_conns"`                        // 硬并发上限，<=0 视为 1
	Priority   int       `json:"priority"`                         // 越小越优先
	ModelsJSON string    `json:"-" gorm:"column:models;type:text"` // []public.Model
	CreatedAt  time.Time `json:"created_at"`
	UpdatedAt  time.Time `json:"updated_at"`

	// 运行态（内存，非 DB）
	Models             []*public.Model `json:"models" gorm:"-"`
	ActiveConns        int32           `json:"-" gorm:"-"` // atomic
	activePool         *int32          // shared by every registry revision of this backend ID
	affinityGeneration string          // stable across price changes, reset on endpoint/credential changes
	RecentFailures     int32           `json:"-" gorm:"-"` // atomic
	CooldownUntil      int64           `json:"-" gorm:"-"` // atomic, unix ns
	LatencyEMA         uint64          `json:"-" gorm:"-"` // atomic float64bits（健康检查 RTT ms）
	Healthy            int32           `json:"-" gorm:"-"` // atomic bool（健康检查结果）
	cacheHit           cacheHitEMA
	cachePool          *cacheHitEMA // shared only within the same endpoint and credential generation
	ReliabilityEMA     uint64       `json:"-" gorm:"-"` // atomic float64bits（真实请求可靠性 EMA，未初始化=0.5 中性值）
	TTFTEMA            uint64       `json:"-" gorm:"-"`
	ResponseEMA        uint64       `json:"-" gorm:"-"`
}

type DirectBackendView struct {
	ID                string             `json:"id"`
	Name              string             `json:"name"`
	Format            string             `json:"format"`
	Formats           public.ChatFormats `json:"formats"`
	Priority          int                `json:"priority"`
	IPPM              float64            `json:"ippm"`
	OPPM              float64            `json:"oppm"`
	CIPPM             float64            `json:"cippm"`
	Priced            bool               `json:"priced"`
	Healthy           bool               `json:"healthy"`
	InCooldown        bool               `json:"in_cooldown"`
	ActiveConns       int32              `json:"active_conns"`
	MaxConns          int                `json:"max_conns"`
	HealthLatencyMs   float64            `json:"health_latency_ms"`
	TTFTMs            float64            `json:"ttft_ms"`
	ResponseLatencyMs float64            `json:"response_latency_ms"`
	ReliabilityEMA    float64            `json:"reliability_ema"`
	CacheHitEMA       float64            `json:"cache_hit_ema"`
	RecentFailures    int32              `json:"recent_failures"`
	DirectBackendUsageStat
}

type DirectSupplySummary struct {
	Count   int        `json:"count"`
	Healthy int        `json:"healthy"`
	Input   [2]float64 `json:"input"`
	Output  [2]float64 `json:"output"`
	Cached  [2]float64 `json:"cached"`
	Priced  bool       `json:"priced"`
}

func (b *DirectBackend) ObserveRequestLatency(ms float64, stream bool) {
	field := &b.ResponseEMA
	if stream {
		field = &b.TTFTEMA
	}
	for {
		old := atomic.LoadUint64(field)
		next := ms
		if old != 0 {
			next = 0.2*ms + 0.8*math.Float64frombits(old)
		}
		if atomic.CompareAndSwapUint64(field, old, math.Float64bits(next)) {
			return
		}
	}
}

func (b *DirectBackend) GetTTFTEMA() float64 {
	return math.Float64frombits(atomic.LoadUint64(&b.TTFTEMA))
}

func (b *DirectBackend) GetResponseEMA() float64 {
	return math.Float64frombits(atomic.LoadUint64(&b.ResponseEMA))
}

func (b *DirectBackend) cacheCounter() *cacheHitEMA {
	if b.cachePool != nil {
		return b.cachePool
	}
	return &b.cacheHit
}

func (b *DirectBackend) UpdateCacheHit(h float64) { b.cacheCounter().update(h) }
func (b *DirectBackend) GetCacheHitEMA() float64  { return b.cacheCounter().value() }

// UpdateReliability 以 EMA(alpha=0.2) 更新真实请求可靠性。
// 每次真实 Direct 请求成功采样 1、5xx/网络错误采样 0；健康检查不得调用本方法（不伪造成功样本）。
// 未初始化时以 0.5 中性值起步，避免新后端被误判。
func (b *DirectBackend) UpdateReliability(sample float64) {
	if sample < 0 {
		sample = 0
	}
	if sample > 1 {
		sample = 1
	}
	const alpha = 0.2
	for {
		old := atomic.LoadUint64(&b.ReliabilityEMA)
		var prev float64
		if old == 0 {
			prev = 0.5 // 中性值
		} else {
			prev = math.Float64frombits(old)
		}
		next := alpha*sample + (1-alpha)*prev
		if atomic.CompareAndSwapUint64(&b.ReliabilityEMA, old, math.Float64bits(next)) {
			return
		}
	}
}

// GetReliabilityEMA 返回当前可靠性 EMA；未初始化返回 0.5 中性值。
func (b *DirectBackend) GetReliabilityEMA() float64 {
	old := atomic.LoadUint64(&b.ReliabilityEMA)
	if old == 0 {
		return 0.5
	}
	return math.Float64frombits(old)
}

func (b *DirectBackend) ChatFormats() public.ChatFormats {
	return public.NewChatFormats(b.Formats).WithDefault(b.Format)
}

// ModelChatFormats resolves an override without materializing inherited defaults in ModelsJSON.
func (b *DirectBackend) ModelChatFormats(m *public.Model) public.ChatFormats {
	if m.UpstreamFormats == (public.ChatFormats{}) && m.UpstreamFormat == "" {
		return b.ChatFormats()
	}
	return m.UpstreamFormats.WithDefault(m.UpstreamFormat)
}

func normalizeDirectModels(models []*public.Model) error {
	for _, m := range models {
		if m == nil || m.Name == "" {
			return fmt.Errorf("missing direct model name")
		}
		if m.UpstreamFormats == (public.ChatFormats{}) && m.UpstreamFormat == "" {
			continue
		}
		formats, err := public.NormalizeChatFormats(m.UpstreamFormat, m.UpstreamFormats.List())
		if err != nil {
			return fmt.Errorf("model %q: %w", m.Name, err)
		}
		m.UpstreamFormat, m.UpstreamFormats = formats[0], public.NewChatFormats(formats)
	}
	return nil
}

func (b *DirectBackend) SetAuth(h http.Header, protocol string) {
	if protocol == public.FormatAnthropic {
		h.Set("anthropic-version", "2023-06-01")
		if b.APIKey != "" {
			h.Set("x-api-key", b.APIKey)
		}
	} else if b.APIKey != "" {
		h.Set("Authorization", "Bearer "+b.APIKey)
	}
}

func (b *DirectBackend) normalizeFormats() error {
	formats, err := public.NormalizeChatFormats(b.Format, b.Formats)
	if err != nil {
		return err
	}
	b.Format, b.Formats = formats[0], formats
	return nil
}

func (b *DirectBackend) BeforeSave(tx *gorm.DB) error {
	if err := b.normalizeFormats(); err != nil {
		return err
	}
	if b.Models != nil {
		if err := normalizeDirectModels(b.Models); err != nil {
			return err
		}
		data, err := json.Marshal(b.Models)
		if err != nil {
			return err
		}
		b.ModelsJSON = string(data)
	}
	return nil
}

// AfterFind 反序列化 ModelsJSON → Models（照抄 Client 实现）。
func (b *DirectBackend) AfterFind(tx *gorm.DB) error {
	// An unsupported legacy row must not prevent other backends from loading.
	if err := b.normalizeFormats(); err != nil {
		log.Printf("direct backend %s: invalid formats, skipped", b.ID)
		b.Enabled = false
	}
	if b.ModelsJSON != "" {
		var models []*public.Model
		if json.Unmarshal([]byte(b.ModelsJSON), &models) != nil || normalizeDirectModels(models) != nil {
			log.Printf("direct backend %s: invalid model configuration, skipped", b.ID)
			b.Enabled, b.Models = false, nil
			return nil
		}
		b.Models = models
	}
	return nil
}

// ---- 原子方法（与 Client 同名同语义，独立实现） ----

func (b *DirectBackend) IncrActive() {
	atomic.AddInt32(b.activeCounter(), 1)
}

func (b *DirectBackend) DecrActive() {
	atomic.AddInt32(b.activeCounter(), -1)
}

func (b *DirectBackend) GetActive() int32 {
	return atomic.LoadInt32(b.activeCounter())
}

func (b *DirectBackend) activeCounter() *int32 {
	if b.activePool != nil {
		return b.activePool
	}
	return &b.ActiveConns
}

func (b *DirectBackend) tryReserve() bool {
	limit := max(1, b.MaxConns)
	for {
		n := b.GetActive()
		if int(n) >= limit {
			return false
		}
		if atomic.CompareAndSwapInt32(b.activeCounter(), n, n+1) {
			return true
		}
	}
}

func (b *DirectBackend) IncrFailures() {
	atomic.AddInt32(&b.RecentFailures, 1)
	// Direct 冷却始终开启（不受 LB_COOLDOWN_ENABLED 开关限制）：
	// 无 P0 前置时也需要故障隔离。
	b.TripCooldown()
}

func (b *DirectBackend) ResetFailures() {
	atomic.StoreInt32(&b.RecentFailures, 0)
	b.ClearCooldown()
}

func (b *DirectBackend) GetFailures() int32 {
	return atomic.LoadInt32(&b.RecentFailures)
}

// TripCooldown 按 RecentFailures 指数退避设置冷却：base × 2^(failures-1)，上限 max。
// 冷却参数复用 P0 的 LBCooldownBaseMs/MaxMs。
func (b *DirectBackend) TripCooldown() {
	base := time.Duration(configs.Config.LBCooldownBaseMs) * time.Millisecond
	max := time.Duration(configs.Config.LBCooldownMaxMs) * time.Millisecond
	if base <= 0 {
		base = 5 * time.Second
	}
	if max <= 0 {
		max = 5 * time.Minute
	}
	n := b.GetFailures()
	if n < 1 {
		n = 1
	}
	d := base << uint(n-1)
	if n > 30 || d > max || d <= 0 {
		d = max
	}
	atomic.StoreInt64(&b.CooldownUntil, time.Now().Add(d).UnixNano())
}

func (b *DirectBackend) InCooldown() bool {
	u := atomic.LoadInt64(&b.CooldownUntil)
	return u != 0 && time.Now().UnixNano() < u
}

func (b *DirectBackend) ClearCooldown() {
	atomic.StoreInt64(&b.CooldownUntil, 0)
}

// SetLatencyEMA 更新健康检查 RTT 的 EMA 平滑值（alpha 复用 LBEMAAplha）。
func (b *DirectBackend) SetLatencyEMA(ms float64) {
	alpha := configs.Config.LBEMAAplha
	if alpha <= 0 || alpha > 1 {
		alpha = 0.3
	}
	prev := math.Float64frombits(atomic.LoadUint64(&b.LatencyEMA))
	var next float64
	if prev == 0 {
		next = ms
	} else {
		next = alpha*ms + (1-alpha)*prev
	}
	atomic.StoreUint64(&b.LatencyEMA, math.Float64bits(next))
}

func (b *DirectBackend) GetLatencyEMA() float64 {
	return math.Float64frombits(atomic.LoadUint64(&b.LatencyEMA))
}

func (b *DirectBackend) SetHealthy(ok bool) {
	v := int32(0)
	if ok {
		v = 1
	}
	atomic.StoreInt32(&b.Healthy, v)
}

func (b *DirectBackend) IsHealthy() bool {
	return atomic.LoadInt32(&b.Healthy) == 1
}

func (b *DirectBackend) modelOffer(model string) (ChatPrice, public.ChatFormats, bool) {
	for _, m := range b.Models {
		if m.Name == model {
			return ChatPrice{m.IPPM, m.OPPM, m.CIPPM}, b.ModelChatFormats(m), true
		}
	}
	return ChatPrice{}, public.ChatFormats{}, false
}

func (b *DirectBackend) PriceFor(model string) (ippm, oppm, cippm float64, ok bool) {
	price, _, ok := b.modelOffer(model)
	return price.IPPM, price.OPPM, price.CIPPM, ok
}

// DirectBackendDB 持久化访问层。
type DirectBackendDB struct {
	db *gorm.DB
}

func NewDirectBackendDB(db *gorm.DB) *DirectBackendDB {
	if err := db.AutoMigrate(&DirectBackend{}); err != nil {
		log.Fatalf("迁移DirectBackend表失败: %v", err)
	}
	return &DirectBackendDB{db: db}
}

// List 返回全部后端（含 disabled，CLI 用）。
func (d *DirectBackendDB) List() ([]*DirectBackend, error) {
	var backends []*DirectBackend
	result := d.db.Order("priority ASC, created_at ASC").Find(&backends)
	return backends, result.Error
}

func (d *DirectBackendDB) Save(b *DirectBackend) error {
	return d.db.Save(b).Error
}

func (d *DirectBackendDB) SetEnabled(id string, enabled bool) error {
	return d.db.Model(&DirectBackend{}).Where("id = ?", id).Update("enabled", enabled).Error
}

func (d *DirectBackendDB) Delete(id string) error {
	return d.db.Delete(&DirectBackend{}, "id = ?", id).Error
}
