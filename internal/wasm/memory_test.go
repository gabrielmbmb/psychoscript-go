package wasm

import (
	"bytes"
	"testing"
)

func TestLinearMemory(t *testing.T) {
	pool := make(memoryPool, 1)
	const limit = 16 * pageSize
	mem := pool.Allocate(pageSize, limit)
	initial := mem.Reallocate(pageSize)
	initial[0] = 42

	// Force growth beyond the initial reserve and dirty the last byte.
	grown := mem.Reallocate(limit)
	if grown[0] != 42 || !bytes.Equal(grown[pageSize:], make([]byte, limit-pageSize)) {
		t.Fatal("growth must preserve existing bytes and zero the rest")
	}
	grown[limit-1] = 43
	if mem.Reallocate(limit+1) != nil {
		t.Fatal("exceeded linear memory limit")
	}
	mem.Free()
	if len(pool) != 1 {
		t.Fatal("small buffer was not cached")
	}

	// Re-grow all the way through the previous instance's high water mark.
	next := pool.Allocate(pageSize, limit)
	if len(pool) != 0 || len(next.Reallocate(pageSize)) != pageSize {
		t.Fatal("expected exclusive reuse at the new module's initial size")
	}
	if !bytes.Equal(next.Reallocate(limit), make([]byte, limit)) {
		t.Fatal("previous module's bytes were exposed")
	}
	other := pool.Allocate(pageSize, limit)
	other.Reallocate(pageSize)[0] = 1
	if next.Reallocate(limit)[0] != 0 {
		t.Fatal("live modules share memory")
	}
	next.Free()
	other.Free()
}

func TestLargeMemoryNotCached(t *testing.T) {
	pool := make(memoryPool, 1)
	const size = maxIdleBytes + pageSize
	mem := pool.Allocate(size, size)
	mem.Reallocate(size)
	mem.Free()
	if len(pool) != 0 {
		t.Fatal("retained oversized memory")
	}
}
