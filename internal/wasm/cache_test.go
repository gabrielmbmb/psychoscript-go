package wasm

import (
	"context"
	"path/filepath"
	"sync"
	"testing"
)

func TestConcurrentConstructors(t *testing.T) {
	// Exercise both constructors on first use; no WASM compilation needed.
	dir := filepath.Join(t.TempDir(), "cache")
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			path := ""
			if i%2 == 0 {
				path = dir
			}
			rt, cache, err := newRuntime(t.Context(), 2048, path)
			if err != nil {
				t.Error(err)
				return
			}
			if (path == "") != (cache == nil) {
				t.Error("unexpected cache configuration")
			}
			engine := Engine{runtime: rt, cache: cache}
			if err := engine.Close(t.Context()); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
}

func TestCachedEngine(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "cache")
	first, err := NewEngine(t.Context(), 2048, 2, dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := first.Close(t.Context()); err != nil {
		t.Fatal(err)
	}

	// A failed bootstrap must clean up its own compiler without damaging
	// the cache. The initial 44 pages don't leave room for the built-ins.
	if broken, err := NewEngine(t.Context(), 44, 1, dir); err == nil {
		_ = broken.Close(t.Context())
		t.Fatal("bootstrap exceeded memory limit")
	}
	e, err := NewEngine(t.Context(), 64, 1, dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := e.Close(context.Background()); err != nil {
			t.Error(err)
		}
	})
	t.Run("busy exchange", func(t *testing.T) { testInterrupt(t, e) })
	t.Run("memory isolation", func(t *testing.T) { testMemoryIsolation(t, e) })
	t.Run("memory limit", func(t *testing.T) {
		mem := newInstance(t, e).module.Memory()
		if _, ok := mem.Grow(65 - mem.Size()/pageSize); ok {
			t.Fatal("cached module inherited the earlier runtime's memory limit")
		}
	})
}
