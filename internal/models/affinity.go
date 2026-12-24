package models

import (
	"container/list"
	"hash/fnv"
	"sync"
	"sync/atomic"
	"time"
)

// AffinityTarget identifies one Direct endpoint or Personal engine generation.
type AffinityTarget struct {
	ClientID            string
	RouteID, Generation string
	IsDirect            bool
}

type AffinityEntry struct {
	ClientID             string // 众包 clientID 或 "direct:"+backendID
	RouteID, Generation  string
	IsDirect             bool
	ExpireAt             int64 // unix ns，滑动 TTL
	LeaseUntil           int64 // unix ns，0=无租约；粘住的目标临时不可用时保留等待回迁
	MissCount            int32 // 连续实测低命中次数
	Fallback             AffinityTarget
	FallbackSuccesses    int32
	RateLimitFailures    int32
	RateLimitWindowStart int64
	binding, revision    uint64 // Same-binding successes can merge; stale failures cannot change a newer binding.
	handoffRevision      uint64 // changes on a new diversion, a primary failure or fallback feedback
}

func (a AffinityEntry) target() AffinityTarget {
	return AffinityTarget{ClientID: a.ClientID, RouteID: a.RouteID, Generation: a.Generation, IsDirect: a.IsDirect}
}

// AffinityStats 亲和聚合计数快照（供每分钟聚合日志/监控）。
// 计数为自上次 Stats() 读取以来的增量（读取即清零）。
type AffinityStats struct {
	Hits               int64 // affinity lookups that found an entry
	SuccessfulHits     int64 // completed responses served by the primary binding
	TemporaryFallbacks int64 // completed responses served by the leased fallback
	Promotions         int64 // temporary fallbacks promoted to primary bindings
	Recoveries         int64 // leased primary bindings that served a successful response
	Rebinds            int64 // completed primary target changes
	Evictions          int64 // LRU, lazy-expiry and janitor evictions
	MissDeletes        int64 // bindings deleted after measured low cache hits
}

type AffinityDiversion struct {
	At             time.Time
	CountRateLimit bool // first verified primary rate limit for this logical request
	RetryAt        time.Time
}

// AffinityStore 会话亲和存储接口。P4 换 Redis 实现时接口不变。
type AffinityStore interface {
	Peek(key string) (AffinityEntry, bool)          // Shadow lookup without LRU, eviction or stats changes.
	Get(key string) (AffinityEntry, bool)           // 过期即 miss（惰性删除）
	Touch(key, clientID string, isDirect bool)      // 写入/续期；换目标时 MissCount/Lease 清零
	MarkLease(key string)                           // 目标临时不可用：设置 LeaseUntil=now+lease，不删
	MarkLeaseAt(key, clientID string, at time.Time) // 首次观察到此目标不可用时起算
	ConfirmChatWinner(key, clientID string) bool    // 原子地确认完整成功、遵守租约，返回是否命中原目标
	ConfirmChatRoute(key, clientID, routeID, generation string) bool
	MarkSupplyLease(key string, observed *AffinityEntry, diversion AffinityDiversion) time.Time
	RecordSupplyFallbackFailure(key string, observed, failed AffinityEntry) AffinityEntry
	ConfirmSupply(key string, observed, winner AffinityEntry, replace bool, lowHit bool, missLimit int) bool
	LeaseExpired(key string) bool // 无记录或 LeaseUntil 过期 → true
	RecordMiss(key string) int32  // MissCount++，返回新值（达到 K 由调用方 Delete）
	Delete(key string)
	Len() int             // 监控/测试
	Stats() AffinityStats // 读取并清零增量计数
	Close()               // 停止后台 janitor（测试用）
}

const affinityShards = 32

type affinityNode struct {
	key   string
	entry AffinityEntry
}

type affinityShard struct {
	mu       sync.Mutex
	m        map[string]*list.Element
	lru      *list.List // 队头最新，队尾最旧
	sequence uint64     // guarded by mu, never reused after eviction
}

type memoryAffinityStore struct {
	shards      [affinityShards]*affinityShard
	ttl         time.Duration
	lease       time.Duration
	maxPerShard int
	done        chan struct{}
	now         func() time.Time

	// 聚合计数（原子，Stats() 读取即清零）
	hits               atomic.Int64
	successfulHits     atomic.Int64
	temporaryFallbacks atomic.Int64
	promotions         atomic.Int64
	recoveries         atomic.Int64
	rebinds            atomic.Int64
	evictions          atomic.Int64
	missDeletes        atomic.Int64
}

// NewMemoryAffinityStore 创建内存亲和存储。ttl 为滑动过期，lease 为回迁租约时长。
func NewMemoryAffinityStore(ttl, lease time.Duration, maxEntries int) AffinityStore {
	if ttl <= 0 {
		ttl = 20 * time.Minute
	}
	if lease <= 0 {
		lease = 60 * time.Second
	}
	if maxEntries <= 0 {
		maxEntries = 100000
	}
	perShard := maxEntries / affinityShards
	if perShard < 1 {
		perShard = 1
	}
	s := &memoryAffinityStore{
		ttl:         ttl,
		lease:       lease,
		maxPerShard: perShard,
		done:        make(chan struct{}),
		now:         time.Now,
	}
	for i := 0; i < affinityShards; i++ {
		s.shards[i] = &affinityShard{
			m:   make(map[string]*list.Element),
			lru: list.New(),
		}
	}
	go s.janitor()
	return s
}

func (s *memoryAffinityStore) shardFor(key string) *affinityShard {
	h := fnv.New32a()
	h.Write([]byte(key))
	return s.shards[h.Sum32()&(affinityShards-1)]
}

func (s *memoryAffinityStore) Close() {
	select {
	case <-s.done:
	default:
		close(s.done)
	}
}

func (s *memoryAffinityStore) janitor() {
	ticker := time.NewTicker(60 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-s.done:
			return
		case <-ticker.C:
			now := s.now().UnixNano()
			for i := range s.shards {
				sh := s.shards[i]
				sh.mu.Lock()
				for e := sh.lru.Back(); e != nil; {
					prev := e.Prev()
					n := e.Value.(*affinityNode)
					if n.entry.ExpireAt <= now {
						delete(sh.m, n.key)
						sh.lru.Remove(e)
						s.evictions.Add(1)
					}
					e = prev
				}
				sh.mu.Unlock()
			}
		}
	}
}

func (s *memoryAffinityStore) Peek(key string) (AffinityEntry, bool) {
	sh := s.shardFor(key)
	sh.mu.Lock()
	defer sh.mu.Unlock()
	if e := sh.m[key]; e != nil {
		if entry := e.Value.(*affinityNode).entry; entry.ExpireAt > s.now().UnixNano() {
			return entry, true
		}
	}
	return AffinityEntry{}, false
}

func (s *memoryAffinityStore) Get(key string) (AffinityEntry, bool) {
	sh := s.shardFor(key)
	sh.mu.Lock()
	defer sh.mu.Unlock()
	e, ok := sh.m[key]
	if !ok {
		return AffinityEntry{}, false
	}
	n := e.Value.(*affinityNode)
	if n.entry.ExpireAt <= s.now().UnixNano() {
		delete(sh.m, key)
		sh.lru.Remove(e)
		s.evictions.Add(1)
		return AffinityEntry{}, false
	}
	sh.lru.MoveToFront(e)
	s.hits.Add(1)
	return n.entry, true
}

func (s *memoryAffinityStore) Touch(key, clientID string, isDirect bool) {
	sh := s.shardFor(key)
	sh.mu.Lock()
	defer sh.mu.Unlock()
	now := s.now().UnixNano()
	target := AffinityTarget{ClientID: clientID, IsDirect: isDirect}
	if e := sh.m[key]; e != nil {
		old := &e.Value.(*affinityNode).entry
		if old.ExpireAt > now && old.ClientID == clientID && old.IsDirect == isDirect {
			target = old.target()
		}
	}
	s.touchLocked(sh, key, target, now)
}

func (s *memoryAffinityStore) touchLocked(sh *affinityShard, key string, target AffinityTarget, now int64) {
	sh.sequence++
	fresh := AffinityEntry{
		ClientID: target.ClientID, IsDirect: target.IsDirect, RouteID: target.RouteID, Generation: target.Generation,
		ExpireAt: now + s.ttl.Nanoseconds(), binding: sh.sequence, revision: sh.sequence,
	}
	if e := sh.m[key]; e != nil {
		old := &e.Value.(*affinityNode).entry
		if old.ExpireAt > now && old.target() == target {
			old.ExpireAt, old.revision = fresh.ExpireAt, fresh.revision
		} else {
			if old.ExpireAt > now {
				s.rebinds.Add(1)
			}
			*old = fresh
		}
		sh.lru.MoveToFront(e)
		return
	}
	n := &affinityNode{key: key, entry: fresh}
	e := sh.lru.PushFront(n)
	sh.m[key] = e
	// LRU 逐出
	for sh.lru.Len() > s.maxPerShard {
		oldest := sh.lru.Back()
		if oldest == nil {
			break
		}
		on := oldest.Value.(*affinityNode)
		delete(sh.m, on.key)
		sh.lru.Remove(oldest)
		s.evictions.Add(1)
	}
}

func (s *memoryAffinityStore) MarkLease(key string) {
	sh := s.shardFor(key)
	sh.mu.Lock()
	defer sh.mu.Unlock()
	if e := sh.m[key]; e != nil {
		e.Value.(*affinityNode).entry.LeaseUntil = s.now().Add(s.lease).UnixNano()
	}
}

func (s *memoryAffinityStore) MarkLeaseAt(key, clientID string, at time.Time) {
	sh := s.shardFor(key)
	sh.mu.Lock()
	defer sh.mu.Unlock()
	if e, ok := sh.m[key]; ok {
		n := e.Value.(*affinityNode)
		until := at.Add(s.lease).UnixNano()
		if n.entry.ClientID == clientID && (n.entry.LeaseUntil == 0 || until < n.entry.LeaseUntil) {
			n.entry.LeaseUntil = until
		}
	}
}

func (s *memoryAffinityStore) ConfirmChatWinner(key, clientID string) bool {
	return s.ConfirmChatRoute(key, clientID, "", "")
}

func (s *memoryAffinityStore) ConfirmChatRoute(key, clientID, routeID, generation string) bool {
	sh := s.shardFor(key)
	sh.mu.Lock()
	defer sh.mu.Unlock()
	now := s.now().UnixNano()
	hit := false
	if e := sh.m[key]; e != nil {
		entry := &e.Value.(*affinityNode).entry
		hit = entry.ExpireAt > now && entry.ClientID == clientID
		if hit && (routeID != "" || generation != "") {
			hit = entry.RouteID == routeID && entry.Generation == generation
		}
		if !hit && entry.ExpireAt > now && entry.LeaseUntil > now {
			return false
		}
		entry.LeaseUntil = 0
	}
	s.touchLocked(sh, key, AffinityTarget{ClientID: clientID, RouteID: routeID, Generation: generation}, now)
	return hit
}

func (a AffinityEntry) sameSupply(b AffinityEntry) bool {
	return a.target() == b.target()
}

const (
	affinityRateLimitWindow    = 10 * time.Minute
	affinityRateLimitThreshold = 2
	affinityFallbackThreshold  = 2
)

func (sh *affinityShard) currentSupply(key string, observed AffinityEntry, now int64) *AffinityEntry {
	e := sh.m[key]
	if e == nil {
		return nil
	}
	entry := &e.Value.(*affinityNode).entry
	if entry.ExpireAt <= now || entry.binding != observed.binding || !entry.sameSupply(observed) ||
		entry.revision != observed.revision || entry.handoffRevision != observed.handoffRevision {
		return nil
	}
	return entry
}

// MarkSupplyLease publishes the lease and its evidence together. Only the
// initiating request may use the updated snapshot for a retry or handoff.
func (s *memoryAffinityStore) MarkSupplyLease(key string, observed *AffinityEntry, diversion AffinityDiversion) time.Time {
	sh := s.shardFor(key)
	sh.mu.Lock()
	defer sh.mu.Unlock()
	entry := sh.currentSupply(key, *observed, s.now().UnixNano())
	if entry == nil {
		return time.Time{}
	}
	if entry.LeaseUntil == 0 {
		entry.LeaseUntil = diversion.At.Add(s.lease).UnixNano()
	}
	until := time.Unix(0, entry.LeaseUntil)
	if diversion.CountRateLimit && !diversion.RetryAt.After(until) {
		at := diversion.At.UnixNano()
		elapsed := at - entry.RateLimitWindowStart
		if entry.RateLimitFailures == 0 || elapsed < 0 || elapsed >= int64(affinityRateLimitWindow) {
			entry.RateLimitWindowStart = at
			entry.RateLimitFailures = 0
			entry.FallbackSuccesses = 0
		}
		entry.RateLimitFailures = min(entry.RateLimitFailures+1, affinityRateLimitThreshold)
	}
	// A second primary failure also fences off older successes, without renewing the lease.
	entry.handoffRevision++
	*observed = *entry
	return until
}

// Return only this request's own change, never a newer concurrent observation.
func (s *memoryAffinityStore) RecordSupplyFallbackFailure(key string, observed, failed AffinityEntry) AffinityEntry {
	sh := s.shardFor(key)
	sh.mu.Lock()
	defer sh.mu.Unlock()
	entry := sh.currentSupply(key, observed, s.now().UnixNano())
	if entry == nil || entry.Fallback.ClientID == "" || entry.Fallback != failed.target() {
		return observed
	}
	entry.Fallback = AffinityTarget{}
	entry.FallbackSuccesses = 0
	entry.handoffRevision++
	return *entry
}

func (s *memoryAffinityStore) ConfirmSupply(key string, observed, winner AffinityEntry, replace, lowHit bool, missLimit int) bool {
	sh := s.shardFor(key)
	sh.mu.Lock()
	defer sh.mu.Unlock()
	now := s.now().UnixNano()
	e := sh.m[key]
	if e == nil || e.Value.(*affinityNode).entry.ExpireAt <= now {
		if observed.ClientID == "" {
			s.touchLocked(sh, key, winner.target(), now)
		}
		return false
	}
	entry := &e.Value.(*affinityNode).entry
	if entry.binding != observed.binding || !entry.sameSupply(observed) || entry.handoffRevision != observed.handoffRevision {
		return false
	}
	if entry.sameSupply(winner) {
		// Merge parallel successes on the same primary, but never let a late
		// success clear a newer diversion or another generation's evidence.
		if entry.revision != observed.revision && entry.LeaseUntil != 0 {
			return false
		}
		s.successfulHits.Add(1)
		if entry.LeaseUntil != 0 {
			s.recoveries.Add(1)
		}
		if missLimit > 0 {
			if !lowHit {
				entry.MissCount = 0
			} else {
				entry.MissCount++
				if int(entry.MissCount) >= missLimit {
					delete(sh.m, key)
					sh.lru.Remove(e)
					s.missDeletes.Add(1)
					return true
				}
			}
		}
		entry.LeaseUntil = 0
		entry.Fallback, entry.FallbackSuccesses = AffinityTarget{}, 0
		entry.RateLimitFailures, entry.RateLimitWindowStart = 0, 0
		s.touchLocked(sh, key, winner.target(), now)
		return true
	}
	if entry.revision != observed.revision {
		return false
	}
	if !replace && entry.LeaseUntil > now {
		if entry.Fallback != winner.target() {
			entry.Fallback, entry.FallbackSuccesses = winner.target(), 0
		}
		entry.FallbackSuccesses = min(entry.FallbackSuccesses+1, affinityFallbackThreshold)
		entry.handoffRevision++
		s.temporaryFallbacks.Add(1)
		elapsed := now - entry.RateLimitWindowStart
		if entry.RateLimitFailures < affinityRateLimitThreshold || elapsed < 0 || elapsed >= int64(affinityRateLimitWindow) ||
			entry.FallbackSuccesses < affinityFallbackThreshold {
			entry.ExpireAt = now + s.ttl.Nanoseconds()
			sh.lru.MoveToFront(e)
			return false
		}
		s.promotions.Add(1)
	}
	s.touchLocked(sh, key, winner.target(), now)
	return false
}

func (s *memoryAffinityStore) LeaseExpired(key string) bool {
	sh := s.shardFor(key)
	sh.mu.Lock()
	defer sh.mu.Unlock()
	e, ok := sh.m[key]
	if !ok {
		return true
	}
	n := e.Value.(*affinityNode)
	return n.entry.LeaseUntil <= s.now().UnixNano()
}

func (s *memoryAffinityStore) RecordMiss(key string) int32 {
	sh := s.shardFor(key)
	sh.mu.Lock()
	defer sh.mu.Unlock()
	if e, ok := sh.m[key]; ok {
		n := e.Value.(*affinityNode)
		n.entry.MissCount++
		return n.entry.MissCount
	}
	return 0
}

func (s *memoryAffinityStore) Delete(key string) {
	sh := s.shardFor(key)
	sh.mu.Lock()
	defer sh.mu.Unlock()
	if e, ok := sh.m[key]; ok {
		delete(sh.m, key)
		sh.lru.Remove(e)
		s.missDeletes.Add(1)
	}
}

// Stats 返回并清零自上次读取以来的增量计数。
func (s *memoryAffinityStore) Stats() AffinityStats {
	return AffinityStats{
		Hits:               s.hits.Swap(0),
		SuccessfulHits:     s.successfulHits.Swap(0),
		TemporaryFallbacks: s.temporaryFallbacks.Swap(0),
		Promotions:         s.promotions.Swap(0),
		Recoveries:         s.recoveries.Swap(0),
		Rebinds:            s.rebinds.Swap(0),
		Evictions:          s.evictions.Swap(0),
		MissDeletes:        s.missDeletes.Swap(0),
	}
}

func (s *memoryAffinityStore) Len() int {
	total := 0
	for i := range s.shards {
		sh := s.shards[i]
		sh.mu.Lock()
		total += len(sh.m)
		sh.mu.Unlock()
	}
	return total
}
