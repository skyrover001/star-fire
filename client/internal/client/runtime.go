package client

import "sync"

// Runtime outlives a control connection so reconnects retain the pool setting and occupied slots.
type Runtime struct {
	mu             sync.Mutex
	ollamaCapacity int
	maxConnections int
	active         int
}

func NewRuntime(maxConnections, ollamaCapacity int) *Runtime {
	r := &Runtime{ollamaCapacity: ollamaCapacity}
	r.setMaxConnections(maxConnections)
	return r
}

func (r *Runtime) setMaxConnections(limit int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.setLimitLocked(limit)
}

func (r *Runtime) setInventoryLimits(limit, capacity int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.ollamaCapacity = capacity
	r.setLimitLocked(limit)
}

func (r *Runtime) setLimitLocked(limit int) {
	if r.ollamaCapacity > 0 && (limit == 0 || limit > r.ollamaCapacity) {
		limit = r.ollamaCapacity
	}
	r.maxConnections = limit
}

func (r *Runtime) limit() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.maxConnections
}

func (r *Runtime) tryReserve() bool {
	if r == nil {
		return true
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	// Count work even before a managed engine joins the shared pool.
	if r.ollamaCapacity > 0 && r.active >= r.maxConnections {
		return false
	}
	r.active++
	return true
}

func (r *Runtime) release() {
	if r != nil {
		r.mu.Lock()
		r.active--
		r.mu.Unlock()
	}
}
