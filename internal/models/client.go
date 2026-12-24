package models

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"math"
	"slices"
	configs "star-fire/config"
	"star-fire/pkg/public"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sashabaranov/go-openai"

	"github.com/gorilla/websocket"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// InferenceEngine represents the type of inference engine used by the client.
type InferenceEngine struct {
	Name        string `json:"name" gorm:"default:ollama"` // e.g. "ollama", "vllm", "openai"
	MaxTokens   int    `json:"max_tokens"`
	NumParallel int    `json:"num_parallel"`
}

type Client struct {
	ID           string    `json:"id" gorm:"primaryKey"`
	IP           string    `json:"ip"`
	Token        string    `json:"token"`
	ModelsJSON   string    `json:"-" gorm:"column:models;type:text"` // 模型列表 JSON，可能超长，MySQL 下必须用 text（默认 varchar(191) 会截断报错）
	Status       string    `json:"status"`
	RegisterTime time.Time `json:"register_time"`
	Latency      int       `json:"latency"`
	UserID       string    `json:"user_id" gorm:"index"`
	CreatedAt    time.Time `json:"created_at"`
	UpdatedAt    time.Time `json:"updated_at"`

	// not in db
	Models           []*public.Model          `json:"models" gorm:"-"`
	EmbeddingModels  []*openai.EmbeddingModel `json:"embedding_models" gorm:"-"`
	ControlConn      *websocket.Conn          `json:"-" gorm:"-"`
	ControlConnMutex sync.Mutex               `json:"-" gorm:"-"`
	controlCtx       context.Context
	controlCancel    context.CancelFunc
	directWriterMu   sync.Mutex
	controlWriterMu  sync.Mutex            `json:"-" gorm:"-"`
	writeCh          chan public.WSMessage `json:"-" gorm:"-"`
	writeDone        chan struct{}         `json:"-" gorm:"-"`
	LatencyMutex     sync.RWMutex          `json:"-" gorm:"-"`
	LastPingTime     int64                 `json:"-" gorm:"-"`
	User             *User                 `json:"user" gorm:"-"`
	InferenceEngine  InferenceEngine       `json:"inference_engine" gorm:"-"`

	// Pool reservations start before dispatch and span all models on this connection.
	chatRouteTurns    sync.Map // model -> *atomic.Uint64, scoped to this connection
	stateMu           sync.RWMutex
	inventoryChanged  chan struct{} // closed on the next inventory publication, guarded by stateMu
	ActiveConnections int32         `json:"-" gorm:"-"`

	// 内存原子计数：最近失败次数（用于 smart 负载均衡失败率维度）
	RecentFailures int32 `json:"-" gorm:"-"`

	// 客户端上行带宽（Mbps），由 client 上报或使用默认值。
	// 用于 smart 负载均衡带宽维度（考虑 client 到 server 的上行带宽）。
	BandwidthMbps float64 `json:"bandwidth_mbps" gorm:"-"`

	// Node-reported pool target. Zero uses the contributor membership default.
	MaxConnectionsOverride int `json:"max_connections" gorm:"-"`

	// 延迟 EMA 平滑值（非 DB 字段，仅内存）
	LatencyEMA float64 `json:"-" gorm:"-"`

	// P0: perfScore 慢变维度离线缓存（math.Float64bits 存储，原子读写；ScoreUpdatedAt==0 表示未初始化）
	CachedStabilityScore uint64 `json:"-" gorm:"-"`
	CachedServiceScore   uint64 `json:"-" gorm:"-"`
	ScoreUpdatedAt       int64  `json:"-" gorm:"-"` // unix 秒

	// P0: 熔断冷却截止时间（unix 纳秒，0=无冷却）
	CooldownUntil int64 `json:"-" gorm:"-"`

	cacheHit cacheHitEMA
}

// A pin identifies a single quote. If even one retained route still has its
// old generation, keep that model's whole snapshot until rotation is complete.
func priceSafeInventory(previous, next []*public.Model) []*public.Model {
	pinned := make(map[string]*public.Model)
	for _, m := range previous {
		if len(m.Routes) != 0 {
			pinned[m.Name] = m
		}
	}
	var filtered []*public.Model
	for i, m := range next {
		old := pinned[m.Name]
		if old == nil || len(m.Routes) == 0 || (old.IPPM == m.IPPM && old.OPPM == m.OPPM && old.CIPPM == m.CIPPM) {
			continue
		}
		generations := make(map[string]string, len(old.Routes))
		for _, r := range old.Routes {
			generations[r.ID] = r.Generation
		}
		for _, r := range m.Routes {
			if r.Generation != "" && r.Generation != generations[r.ID] {
				continue
			}
			if filtered == nil {
				filtered = slices.Clone(next)
			}
			filtered[i] = old
			break
		}
	}
	if filtered != nil {
		return filtered
	}
	return next
}

func (c *Client) UpdateNodeInfo(models []*public.Model, bandwidth float64, limit *int) {
	c.stateMu.Lock()
	defer c.stateMu.Unlock()
	if models != nil {
		c.Models = priceSafeInventory(c.Models, models)
		if c.inventoryChanged != nil {
			close(c.inventoryChanged)
			c.inventoryChanged = nil
		}
	}
	if bandwidth > 0 {
		c.BandwidthMbps = bandwidth
	}
	if limit != nil && *limit >= 0 {
		c.MaxConnectionsOverride = *limit
	}
}

// ModelsSnapshot is replaced as a whole. Treat the returned slice and its models as read-only.
func (c *Client) ModelsSnapshot() []*public.Model {
	c.stateMu.RLock()
	defer c.stateMu.RUnlock()
	return c.Models
}

func (c *Client) ModelSnapshot(name string) *public.Model {
	for _, model := range c.ModelsSnapshot() {
		if model.Name == name {
			return model
		}
	}
	return nil
}

// Only pre-pin nodes need the legacy optimistic update. For pinned models
// the node owns the entire quote + generation snapshot, including in the DB.
func (c *Client) prepareModelPrice(update public.ModelPriceUpdate) *public.Model {
	c.stateMu.Lock()
	defer c.stateMu.Unlock()
	for i, model := range c.Models {
		if model.Name != update.Model {
			continue
		}
		if len(model.Routes) == 0 {
			updated := *model
			updated.IPPM, updated.OPPM, updated.CIPPM = update.IPPM, update.OPPM, update.CIPPM
			models := append([]*public.Model(nil), c.Models...)
			models[i] = &updated
			c.Models = models
		}
		return model
	}
	return nil
}

func (c *Client) nextInventory() <-chan struct{} {
	c.stateMu.Lock()
	defer c.stateMu.Unlock()
	if c.inventoryChanged == nil {
		c.inventoryChanged = make(chan struct{})
	}
	return c.inventoryChanged
}

func (c *Client) pushModelPrice(update public.ModelPriceUpdate, before *public.Model) error {
	var changed <-chan struct{}
	if len(before.Routes) != 0 {
		changed = c.nextInventory() // subscribe before sending, even for a same-price replay
	}
	err := c.SendControl(public.WSMessage{Type: public.MODEL_PRICE_UPDATE, Content: update})
	if err != nil || changed == nil {
		return err
	}

	// Early pin-capable nodes rotate but only advertise on PING. Ask once
	// without touching the outstanding latency probe or waiting for its tick.
	probe := time.NewTimer(250 * time.Millisecond)
	defer probe.Stop()
	deadline := time.NewTimer(2 * time.Second)
	defer deadline.Stop()
	ctx := c.ControlContext()
	for {
		select {
		case <-changed:
			changed = c.nextInventory()
			m := c.ModelSnapshot(update.Model)
			if m == nil || len(m.Routes) == 0 {
				return errors.New("model routes withdrawn during price update")
			}
			if m.IPPM == update.IPPM && m.OPPM == update.OPPM && m.CIPPM == update.CIPPM {
				return nil
			}
		case <-probe.C:
			if err := c.SendControl(public.WSMessage{Type: public.KEEPALIVE, Content: public.PPMessage{Type: public.PING, Timestamp: "0"}}); err != nil {
				return err
			}
		case <-ctx.Done():
			return ctx.Err()
		case <-deadline.C:
			return errors.New("timed out waiting for model price inventory")
		}
	}
}

func (c *Client) getBandwidth() float64 {
	c.stateMu.RLock()
	defer c.stateMu.RUnlock()
	return c.BandwidthMbps
}

func (c *Client) poolLimit(entitlement int) int {
	if c.MaxConnectionsOverride > 0 {
		return min(entitlement, c.MaxConnectionsOverride)
	}
	return entitlement
}

func (c *Client) effectivePoolLimit(entitlement int) int {
	c.stateMu.RLock()
	defer c.stateMu.RUnlock()
	return c.poolLimit(entitlement)
}

func (c *Client) tryReserve(entitlement int) bool {
	c.stateMu.Lock()
	defer c.stateMu.Unlock()
	if int(c.GetActiveConnections()) >= c.poolLimit(entitlement) {
		return false
	}
	c.IncrActiveConnections()
	return true
}

func (c *Client) MarshalJSON() ([]byte, error) {
	c.ControlConnMutex.Lock()
	defer c.ControlConnMutex.Unlock()
	c.stateMu.RLock()
	defer c.stateMu.RUnlock()
	c.LatencyMutex.RLock()
	defer c.LatencyMutex.RUnlock()
	type view Client
	return json.Marshal((*view)(c))
}

// Store bits+1 to reserve zero for uninitialized, even when the first sample is 0%.
type cacheHitEMA struct{ bits uint64 }

func (e *cacheHitEMA) update(h float64) {
	if math.IsNaN(h) {
		return
	}
	h = max(0, min(1, h))
	for {
		old := atomic.LoadUint64(&e.bits)
		next := h
		if old != 0 {
			next = 0.2*h + 0.8*math.Float64frombits(old-1)
		}
		if atomic.CompareAndSwapUint64(&e.bits, old, math.Float64bits(next)+1) {
			return
		}
	}
}

func (e *cacheHitEMA) value() float64 {
	if v := atomic.LoadUint64(&e.bits); v != 0 {
		return math.Float64frombits(v - 1)
	}
	return 0
}

func (c *Client) UpdateCacheHit(h float64) { c.cacheHit.update(h) }
func (c *Client) GetCacheHitEMA() float64  { return c.cacheHit.value() }

// IncrActiveConnections 原子增加当前处理请求数
func (c *Client) IncrActiveConnections() {
	atomic.AddInt32(&c.ActiveConnections, 1)
}

func (c *Client) ReleaseConnection() {
	atomic.AddInt32(&c.ActiveConnections, -1)
}

// GetActiveConnections 原子读取当前处理请求数
func (c *Client) GetActiveConnections() int32 {
	return atomic.LoadInt32(&c.ActiveConnections)
}

// SetLatency 线程安全地更新客户端延迟（毫秒），并维护 EMA 平滑值。
// 使用指数移动平均（EMA）抑制瞬时抖动：ema = α*new + (1-α)*prev。
// α 由 configs.Config.LBEMAAplha 控制，默认 0.3。
func (c *Client) SetLatency(latency int) {
	c.LatencyMutex.Lock()
	defer c.LatencyMutex.Unlock()
	alpha := configs.Config.LBEMAAplha
	if alpha <= 0 || alpha > 1 {
		alpha = 0.3
	}
	if c.LatencyEMA == 0 {
		c.LatencyEMA = float64(latency)
	} else {
		c.LatencyEMA = alpha*float64(latency) + (1-alpha)*c.LatencyEMA
	}
	c.Latency = int(c.LatencyEMA)
}

// GetLatency 线程安全地读取客户端延迟（毫秒，EMA 平滑后）。
func (c *Client) GetLatency() int {
	c.LatencyMutex.RLock()
	defer c.LatencyMutex.RUnlock()
	return c.Latency
}

// Keep one ping outstanding so a slow reply can still be matched to its timestamp.
func (c *Client) StartPing(timestamp int64) bool {
	return atomic.CompareAndSwapInt64(&c.LastPingTime, 0, timestamp)
}

func (c *Client) AcknowledgePing(timestamp int64) bool {
	return timestamp > 0 && atomic.CompareAndSwapInt64(&c.LastPingTime, timestamp, 0)
}

func (c *Client) PingExpired(now, limitMillis int64) bool {
	started := atomic.LoadInt64(&c.LastPingTime)
	return started > 0 && now-started >= limitMillis
}

// IncrFailures 原子增加最近失败次数（smart 负载均衡失败率维度）。
// 若熔断冷却开启，同时按指数退避触发冷却（4xx 路径不调用本方法，天然不触发冷却）。
func (c *Client) IncrFailures() {
	atomic.AddInt32(&c.RecentFailures, 1)
	if configs.Config.LBCooldownEnabled {
		c.TripCooldown()
	}
}

// ResetFailures 原子清零最近失败次数（请求成功时调用），并清除冷却（成功即完全恢复）。
func (c *Client) ResetFailures() {
	atomic.StoreInt32(&c.RecentFailures, 0)
	c.ClearCooldown()
}

// GetFailures 原子读取最近失败次数。
func (c *Client) GetFailures() int32 {
	return atomic.LoadInt32(&c.RecentFailures)
}

// SetCachedScores 由 ScoreRefresher 写入慢变维度分（stab/serv ∈ [0,1]）。
func (c *Client) SetCachedScores(stab, serv float64) {
	atomic.StoreUint64(&c.CachedStabilityScore, math.Float64bits(stab))
	atomic.StoreUint64(&c.CachedServiceScore, math.Float64bits(serv))
	atomic.StoreInt64(&c.ScoreUpdatedAt, time.Now().Unix())
}

// CachedScores 返回缓存分；ok=false 表示从未刷新过（调用方应使用中性值）。
func (c *Client) CachedScores() (stab, serv float64, ok bool) {
	if atomic.LoadInt64(&c.ScoreUpdatedAt) == 0 {
		return 0, 0, false
	}
	return math.Float64frombits(atomic.LoadUint64(&c.CachedStabilityScore)),
		math.Float64frombits(atomic.LoadUint64(&c.CachedServiceScore)), true
}

// TripCooldown 按 RecentFailures 指数退避设置冷却：base × 2^(failures-1)，上限 max。
func (c *Client) TripCooldown() {
	base := time.Duration(configs.Config.LBCooldownBaseMs) * time.Millisecond
	max := time.Duration(configs.Config.LBCooldownMaxMs) * time.Millisecond
	if base <= 0 {
		base = 5 * time.Second
	}
	if max <= 0 {
		max = 5 * time.Minute
	}
	n := c.GetFailures()
	if n < 1 {
		n = 1
	}
	d := base << uint(n-1) // 溢出防护：n-1 > 30 时直接取 max
	if n > 30 || d > max || d <= 0 {
		d = max
	}
	atomic.StoreInt64(&c.CooldownUntil, time.Now().Add(d).UnixNano())
}

// InCooldown 是否处于冷却期。
func (c *Client) InCooldown() bool {
	u := atomic.LoadInt64(&c.CooldownUntil)
	return u != 0 && time.Now().UnixNano() < u
}

// ClearCooldown 清除冷却（成功恢复）。
func (c *Client) ClearCooldown() {
	atomic.StoreInt64(&c.CooldownUntil, 0)
}

func (c *Client) BeforeSave(tx *gorm.DB) error {
	if models := c.ModelsSnapshot(); models != nil {
		data, err := json.Marshal(models)
		if err != nil {
			return err
		}
		c.ModelsJSON = string(data)
	}
	return nil
}

func (c *Client) AfterFind(tx *gorm.DB) error {
	if c.ModelsJSON != "" {
		var models []*public.Model
		if err := json.Unmarshal([]byte(c.ModelsJSON), &models); err != nil {
			return err
		}
		c.Models = models
	}
	return nil
}

type ClientDB struct {
	db *gorm.DB
}

func NewClientDB(db *gorm.DB) *ClientDB {
	if err := db.AutoMigrate(&Client{}); err != nil {
		log.Fatalf("迁移Client表失败: %v", err)
	}
	return &ClientDB{db: db}
}

func (cdb *ClientDB) GetClient(id string) (*Client, error) {
	var client Client
	result := cdb.db.Where("id = ?", id).First(&client)
	return &client, result.Error
}

func (cdb *ClientDB) SaveClient(client *Client) error {
	// GORM mutates timestamps during Save. Persist a snapshot, not the live connection.
	client.ControlConnMutex.Lock()
	client.stateMu.RLock()
	snapshot := Client{
		ID: client.ID, IP: client.IP, Token: client.Token, Status: client.Status,
		RegisterTime: client.RegisterTime, UserID: client.UserID, Latency: client.GetLatency(),
		Models: client.Models, ModelsJSON: client.ModelsJSON,
	}
	client.stateMu.RUnlock()
	client.ControlConnMutex.Unlock()
	return cdb.db.Clauses(clause.OnConflict{
		Columns: []clause.Column{{Name: "id"}},
		DoUpdates: clause.AssignmentColumns([]string{
			"ip", "token", "status", "register_time", "user_id", "latency", "models", "updated_at",
		}),
	}).Create(&snapshot).Error
}

func (cdb *ClientDB) UpdateStatus(id, status string) error {
	return cdb.db.Model(&Client{}).Where("id = ?", id).Update("status", status).Error
}

func (cdb *ClientDB) GetClientsByUser(userID string) ([]*Client, error) {
	var clients []*Client
	result := cdb.db.Where("user_id = ?", userID).Find(&clients)
	return clients, result.Error
}

func (cdb *ClientDB) GetActiveClients() ([]*Client, error) {
	var clients []*Client
	result := cdb.db.Where("status = ?", "connected").Find(&clients)
	return clients, result.Error
}

func (cdb *ClientDB) GetClientsByUserID(userID string) ([]*Client, error) {
	var clients []*Client
	result := cdb.db.Where("user_id = ?", userID).Find(&clients)
	if result.Error != nil {
		return nil, result.Error
	}
	for _, client := range clients {
		if err := client.AfterFind(cdb.db); err != nil {
			log.Printf("after find client error: %v", err)
		}
	}
	return clients, nil
}

func NewClient(id, ip string, conn *websocket.Conn) *Client {
	client := &Client{
		ID:           id,
		IP:           ip,
		ControlConn:  conn,
		Status:       "connecting",
		RegisterTime: time.Now(),
	}
	client.StartControlWriter()
	return client
}

func (c *Client) ControlContext() context.Context {
	c.ControlConnMutex.Lock()
	defer c.ControlConnMutex.Unlock()
	if c.controlCtx == nil {
		c.controlCtx, c.controlCancel = context.WithCancel(context.Background())
	}
	return c.controlCtx
}

func (c *Client) ControlSocket() *websocket.Conn {
	c.ControlConnMutex.Lock()
	defer c.ControlConnMutex.Unlock()
	return c.ControlConn
}

func (c *Client) MarkOnline() {
	c.ControlConnMutex.Lock()
	defer c.ControlConnMutex.Unlock()
	if c.ControlConn != nil {
		c.Status = "online"
	}
}

func (c *Client) IsOnline() bool {
	c.ControlConnMutex.Lock()
	defer c.ControlConnMutex.Unlock()
	return c.Status == "online" && c.ControlConn != nil
}

func (c *Client) CloseControl() {
	_ = c.ControlContext()
	c.ControlConnMutex.Lock()
	conn := c.ControlConn
	c.ControlConn = nil
	c.Status = "offline"
	c.controlCancel()
	c.ControlConnMutex.Unlock()
	if conn != nil {
		_ = conn.Close()
	}
}

// StartControlWriter starts the only goroutine allowed to write to ControlConn.
func (c *Client) StartControlWriter() {
	if !configs.Config.ControlWriterEnabled {
		return
	}
	bufferSize := configs.Config.ControlWriterBufSize
	if bufferSize <= 0 {
		bufferSize = 64
	}
	c.controlWriterMu.Lock()
	if c.writeCh != nil {
		c.controlWriterMu.Unlock()
		return
	}
	c.writeCh = make(chan public.WSMessage, bufferSize)
	c.writeDone = make(chan struct{})
	writeCh := c.writeCh
	writeDone := c.writeDone
	c.controlWriterMu.Unlock()
	go c.controlWriterLoop(writeCh, writeDone)
}

func (c *Client) controlWriterLoop(writeCh <-chan public.WSMessage, writeDone chan<- struct{}) {
	defer close(writeDone)
	for message := range writeCh {
		if err := c.writeControl(message); err != nil {
			return
		}
	}
}

// SendControl queues a control message without blocking request handlers.
// The state lock prevents a send-on-closed-channel race with StopControlWriter.
func (c *Client) SendControl(message public.WSMessage) error {
	if !configs.Config.ControlWriterEnabled {
		return c.writeControl(message)
	}
	c.controlWriterMu.Lock()
	defer c.controlWriterMu.Unlock()
	if c.writeCh == nil {
		// Legacy/restored clients can have a valid connection without going through
		// NewClient. Preserve the old mutex-protected behavior for that case.
		return c.writeControl(message)
	}
	select {
	case <-c.ControlContext().Done():
		return errors.New("client control connection is unavailable")
	default:
	}
	select {
	case c.writeCh <- message:
		return nil
	default:
		log.Printf("control writer: buffer full for client %s, dropping msg type=%s", c.ID, message.Type)
		return errors.New("client control writer buffer is full")
	}
}

func (c *Client) writeControl(message public.WSMessage) (err error) {
	if message.Type == public.CLOSE && message.Content == public.ABORT {
		// SendControl may only enqueue the message. Record the socket writer's result.
		defer func() {
			log.Printf("ts_ms=%d side=gateway fp=%s event=abort_write node=%s write_err=%v", time.Now().UnixMilli(), message.FingerPrint, c.ID, err)
		}()
	}
	c.directWriterMu.Lock()
	defer c.directWriterMu.Unlock()
	conn := c.ControlSocket()
	if conn == nil {
		return errors.New("client control connection is unavailable")
	}
	_ = conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
	if err := conn.WriteJSON(message); err != nil {
		log.Printf("control write to client %s failed: %v", c.ID, err)
		c.CloseControl()
		return err
	}
	return nil
}

// StopControlWriter stops the writer after callers have detached ControlConn.
func (c *Client) StopControlWriter() {
	c.controlWriterMu.Lock()
	if c.writeCh == nil {
		c.controlWriterMu.Unlock()
		return
	}
	writeCh := c.writeCh
	writeDone := c.writeDone
	c.writeCh = nil
	c.writeDone = nil
	close(writeCh)
	c.controlWriterMu.Unlock()
	<-writeDone
}

func (c *Client) SetUser(user *User) {
	c.User = user
	c.UserID = user.ID
}

type ClientFingerprint struct {
	Fingerprint string `json:"fingerprint" gorm:"primaryKey"`
	ClientID    string `json:"client_id" gorm:"index"`
	Status      string `json:"status"` // e.g. "preparing", "transmitting", "completed"
}

type ClientFingerprintDB struct {
	db *gorm.DB
}

func NewClientFingerprintDB(db *gorm.DB) *ClientFingerprintDB {
	if err := db.AutoMigrate(&ClientFingerprint{}); err != nil {
		log.Fatalf("migrate client fingerprint table: %v", err)
	}
	return &ClientFingerprintDB{db: db}
}

func (cfdb *ClientFingerprintDB) SaveFingerprint(fingerprint, clientID, status string) error {
	return cfdb.upsert(fingerprint, clientID, status, "client_id", "status")
}

func (cfdb *ClientFingerprintDB) UpdateFingerprint(fingerprint, clientID, status string) error {
	// A status transition may recreate a missing row, but never reassign an existing one.
	return cfdb.upsert(fingerprint, clientID, status, "status")
}

func (cfdb *ClientFingerprintDB) upsert(fingerprint, clientID, status string, columns ...string) error {
	return cfdb.db.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "fingerprint"}},
		DoUpdates: clause.AssignmentColumns(columns),
	}).Create(&ClientFingerprint{Fingerprint: fingerprint, ClientID: clientID, Status: status}).Error
}

func (cfdb *ClientFingerprintDB) DeleteFingerprint(fingerprint string) error {
	return cfdb.db.Where("fingerprint = ?", fingerprint).Delete(&ClientFingerprint{}).Error
}
