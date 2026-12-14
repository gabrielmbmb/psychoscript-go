package wasm

import (
	"math"

	"github.com/tetratelabs/wazero/experimental"
)

// Only the backing bytes are recycled. Each module gets its own new
// LinearMemory, globals, tables and interpreter. Never cache oversized heaps.
const (
	pageSize       = 64 << 10
	maxIdleBuffers = 4
	maxIdleBytes   = 8 << 20 // per buffer
)

// A bounded, per-engine cache. A burst of concurrent runs cannot leave an
// unbounded number of idle buffers behind, and Runtime.Close drops the cache.
type memoryPool chan []byte

// Allocate implements experimental.MemoryAllocator for non-shared wasm32
// memory. Reserve capacity only, not guest-visible bytes. With the 44-page
// reactor, 56 pages cover small jobs and one 1.5x growth covers the
// measured 75–79 pages for large source and 256 KiB callback frames.
func (pool memoryPool) Allocate(initial, limit uint64) experimental.LinearMemory {
	var buf []byte
	select {
	case buf = <-pool:
	default:
		buf = make([]byte, 0, min(initial+12*pageSize, limit))
	}
	return &linearMemory{pool: pool, buf: buf, limit: limit}
}

type linearMemory struct {
	pool  memoryPool
	buf   []byte
	limit uint64
}

func (m *linearMemory) Reallocate(size uint64) []byte {
	if size < uint64(len(m.buf)) || size > m.limit || size > math.MaxInt {
		return nil
	}
	if capacity := uint64(cap(m.buf)); size > capacity {
		// Grow geometrically, but never allocate more than the configured
		// linear memory limit, even for the spare capacity.
		next := min(max(size, capacity+capacity/2), m.limit, uint64(math.MaxInt))
		buf := make([]byte, size, next)
		copy(buf, m.buf)
		m.buf = buf
	} else {
		m.buf = m.buf[:size]
	}
	return m.buf
}

// Free is called by wazero when it releases the module. WASM memory only
// grows, so the part past len(buf) has never been exposed to the guest.
func (m *linearMemory) Free() {
	buf := m.buf
	m.buf = nil
	if buf == nil || cap(buf) > maxIdleBytes {
		return
	}
	clear(buf)
	select {
	case m.pool <- buf[:0]:
	default:
	}
}
