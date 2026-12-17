package psychoscript

import (
	"context"
	"errors"
	"flag"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

// A fresh process rules out accidentally benchmarking an in-memory cache.
// Changing the worker count must not invalidate previously compiled code.
func TestCompilationCache(t *testing.T) {
	const child = "compilation-cache-child"
	if args := flag.Args(); len(args) == 2 && args[0] == child {
		r := newRuntime(t, Config{CompilationCacheDir: args[1], MemoryPages: 192})
		expect(t, r, "return typeof f", nil, `"undefined"`)
		p := mustCompile(t, r, "return await f(42)")
		got, err := p.Execute(t.Context(), execOpts(Globals{"f": echo}))
		if err != nil || string(got.Value) != "42" {
			t.Fatalf("cached program: %s %v", got.Value, err)
		}
		_, err = r.Execute(t.Context(), "return 'x'.repeat(16*1024*1024).length", execOpts(nil))
		expectKind(t, err, Trap)
		expect(t, r, "return 6*7", nil, "42")
		return
	}

	dir := filepath.Join(t.TempDir(), "nested", "cache")
	cfg := Config{CompilationCacheDir: dir, CompileWorkers: 2}
	r := newRuntime(t, cfg)
	path := cacheEntry(t, dir)
	// Pin mtime before any user script. No execution, JS compilation or
	// subsequent New should add files or rewrite the native code on a hit.
	stamp := time.Unix(1_600_000_000, 0)
	if err := os.Chtimes(path, stamp, stamp); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	expect(t, r, "return await f(21)", Globals{"f": echo}, "21")
	if err := r.Close(t.Context()); err != nil {
		t.Fatal(err)
	}

	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), bin, "-test.run=^TestCompilationCache$", "--", child, dir)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("child: %v\n%s", err, out)
	}
	after, err := os.Stat(cacheEntry(t, dir))
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(before, after) || !before.ModTime().Equal(after.ModTime()) || before.Size() != after.Size() {
		t.Fatal("cache entry was replaced or modified")
	}

	// A truncated cache is an initialization failure, not a reason to run
	// without the requested cache or silently delete user-owned files.
	if err := os.Truncate(path, 0); err != nil {
		t.Fatal(err)
	}
	if broken, err := New(t.Context(), cfg); err == nil {
		_ = broken.Close(t.Context())
		t.Fatal("accepted a truncated cache file")
	}
}

// This pinned compiler writes one file for the one embedded non-host module.
// The interpreter fallback on non-compiler platforms doesn't use a disk cache.
func cacheEntry(t *testing.T, dir string) string {
	t.Helper()
	var files []string
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			files = append(files, path)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(files) == 0 && ((runtime.GOOS != "darwin" && runtime.GOOS != "linux") || (runtime.GOARCH != "arm64" && runtime.GOARCH != "amd64")) {
		t.Skip("no native compiler on this platform")
	}
	if len(files) != 1 {
		t.Fatalf("expected one cache entry, got %v", files)
	}
	return files[0]
}

func TestCompilationCacheConfig(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "cache")
	cfg := Config{CompilationCacheDir: dir}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := New(ctx, cfg); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("cache touched on canceled startup: %v", err)
	}
	if err := os.WriteFile(dir, []byte("not a directory"), 0o600); err != nil {
		t.Fatal(err)
	}
	if r, err := New(t.Context(), cfg); err == nil {
		_ = r.Close(t.Context())
		t.Fatal("cache initialization error ignored")
	}
}
