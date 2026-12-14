// Package wasm hosts the embedded psychoscript reactor. Only this package
// deals with wazero, WASI capabilities, linear memory and the wire protocol.
package wasm

import (
	"bytes"
	"context"
	"crypto/rand"
	_ "embed"
	"errors"
	"fmt"
	"sync"

	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/api"
	"github.com/tetratelabs/wazero/experimental"
	"github.com/tetratelabs/wazero/imports/wasi_snapshot_preview1"
)

//go:embed psychoscript.wasm
var artifact []byte

// Engine shares compiled code and immutable configuration, never live instances.
type Engine struct {
	runtime wazero.Runtime
	cache   wazero.CompilationCache
	module  wazero.CompiledModule
	memory  memoryPool
	config  wazero.ModuleConfig
	image   *Image

	// Lazily keep one pristine, non-stack comparison buffer only for
	// runtimes using Compile. No application source has entered it.
	pristineOnce sync.Once
	pristine     []byte
}

func NewEngine(ctx context.Context, memoryPages uint32, compileWorkers int, cacheDir string) (*Engine, error) {
	runtime, cache, err := newRuntime(ctx, memoryPages, cacheDir)
	if err != nil {
		return nil, err
	}
	engine := &Engine{runtime: runtime, cache: cache, memory: make(memoryPool, maxIdleBuffers)}
	engine.module, err = compile(experimental.WithCompilationWorkers(ctx, compileWorkers), runtime)
	if err != nil && cache != nil {
		err = fmt.Errorf("compile embedded WASM with cache %q: %w", cacheDir, err)
	}
	if err == nil {
		engine.image, _, err = engine.prepare(ctx, nil)
	}
	if err != nil {
		_ = engine.Close(context.WithoutCancel(ctx))
		return nil, err
	}
	engine.config = wazero.NewModuleConfig().
		WithName("").
		WithStartFunctions("_initialize").
		WithSysWalltime().
		WithSysNanotime().
		WithRandSource(rand.Reader)
	return engine, nil
}

func (e *Engine) Close(ctx context.Context) error {
	err := e.runtime.Close(ctx)
	if e.cache != nil {
		// WithCompilationCache transfers ownership of wazero's compiler
		// engine to the cache. Close it last, even if runtime.Close failed.
		err = errors.Join(err, e.cache.Close(ctx))
	}
	return err
}

func compile(ctx context.Context, runtime wazero.Runtime) (wazero.CompiledModule, error) {
	if _, err := wasi_snapshot_preview1.Instantiate(ctx, runtime); err != nil {
		return nil, err
	}
	module, err := runtime.CompileModule(ctx, artifact)
	if err != nil {
		return nil, err
	}
	if err := checkABI(module); err != nil {
		return nil, err
	}
	return module, nil
}

func checkABI(module wazero.CompiledModule) error {
	for _, fn := range module.ImportedFunctions() {
		namespace, name, _ := fn.Import()
		if namespace != wasi_snapshot_preview1.ModuleName || !allowedImport(name) {
			return fmt.Errorf("%w: unexpected import %s.%s", ErrProtocol, namespace, name)
		}
	}

	exports := module.ExportedFunctions()
	if len(module.ImportedMemories()) != 0 || module.ExportedMemories()["memory"] == nil || exports["_start"] != nil {
		return fmt.Errorf("%w: expected a reactor with exported memory", ErrProtocol)
	}

	const i32, i64 = api.ValueTypeI32, api.ValueTypeI64
	for _, sig := range []struct {
		name            string
		params, results []api.ValueType
	}{
		{"ps_abi_version", nil, []byte{i32}},
		{"ps_bootstrap", nil, []byte{i64}},
		{"ps_reserve", []byte{i32}, []byte{i32}},
		{"ps_exchange", []byte{i32}, []byte{i64}},
	} {
		fn := exports[sig.name]
		if fn == nil || !bytes.Equal(fn.ParamTypes(), sig.params) || !bytes.Equal(fn.ResultTypes(), sig.results) {
			return fmt.Errorf("%w: invalid export %s", ErrProtocol, sig.name)
		}
	}
	return nil
}

// These libc imports don't grant access to any host files or environment.
func allowedImport(name string) bool {
	switch name {
	case "random_get", "clock_time_get", "environ_get", "environ_sizes_get",
		"fd_close", "fd_fdstat_get", "fd_filestat_get", "fd_prestat_get",
		"fd_prestat_dir_name", "fd_read", "fd_write", "path_open",
		"poll_oneoff", "proc_exit", "sched_yield":
		return true
	default:
		return false
	}
}

// Instantiate gives the caller exclusive ownership of an anonymous instance.
func (e *Engine) Instantiate(ctx context.Context, image *Image) (*Instance, error) {
	if image == nil {
		image = e.image
	}
	return e.instantiate(ctx, e.config, image)
}

func (e *Engine) instantiate(ctx context.Context, cfg wazero.ModuleConfig, image *Image) (*Instance, error) {
	ctx = experimental.WithMemoryAllocator(ctx, e.memory)
	mod, err := e.runtime.InstantiateModule(ctx, e.module, cfg)
	if err != nil {
		return nil, err
	}
	instance, err := e.install(mod, image)
	if err != nil {
		_ = mod.Close(ctx)
		return nil, err
	}
	return instance, nil
}
