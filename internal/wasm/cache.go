package wasm

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"github.com/tetratelabs/wazero"
)

// Both wazero constructors lazily write the same package-level version
// string in v1.12.0. Serialize construction only, never WASM compilation,
// cache lookups or execution.
var constructorMu sync.Mutex

func newRuntime(ctx context.Context, pages uint32, dir string) (wazero.Runtime, wazero.CompilationCache, error) {
	if dir != "" {
		var err error
		dir, err = cacheDirectory(dir)
		if err != nil {
			return nil, nil, fmt.Errorf("WASM compilation cache: %w", err)
		}
	}

	cfg := wazero.NewRuntimeConfig().
		WithMemoryLimitPages(pages).
		WithCloseOnContextDone(true)
	constructorMu.Lock()
	defer constructorMu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	var cache wazero.CompilationCache
	if dir != "" {
		var err error
		cache, err = wazero.NewCompilationCacheWithDir(dir)
		if err != nil {
			return nil, nil, fmt.Errorf("WASM compilation cache: %w", err)
		}
		cfg = cfg.WithCompilationCache(cache)
	}
	return wazero.NewRuntimeWithConfig(ctx, cfg), cache, nil
}

// Cache entries contain executable code. Reject obvious configuration
// mistakes; the caller must secure the whole path and its contents.
func cacheDirectory(dir string) (string, error) {
	path, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(path, 0o700); err != nil {
		return "", err
	}
	info, err := os.Lstat(path)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", fmt.Errorf("%q must be a directory, not a file or symlink", path)
	}
	if !privateDirectory(info) {
		return "", fmt.Errorf("%q must be owned by the current user and not writable by group or others", path)
	}
	return path, nil
}
