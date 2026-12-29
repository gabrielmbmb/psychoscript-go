// Package wasm hosts the embedded psychoscript reactor. Only this package
// deals with wazero, WASI capabilities, linear memory and the wire protocol.
package wasm

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	_ "embed"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"sync"

	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/api"
	"github.com/tetratelabs/wazero/experimental"
	"github.com/tetratelabs/wazero/imports/wasi_snapshot_preview1"
)

// The interpreter is embedded compressed so the Go binary pays about 1.9 MiB
// instead of 6.1 MiB for the artifact. It is decompressed at most once per
// process, on the first NewEngine, and the same bytes are shared by every
// Engine. gzip's CRC32 and length trailer reject a corrupt copy; build-time
// checks pin the uncompressed digest (see Makefile verify and docs/wasm.md).
//
//go:embed psychoscript.wasm.gz
var compressedArtifact []byte

const maxArtifactBytes = 64 << 20

var (
	artifactOnce sync.Once
	decompressed []byte
	artifactErr  error
)

func loadArtifact() ([]byte, error) {
	artifactOnce.Do(func() { decompressed, artifactErr = decompressArtifact(compressedArtifact) })
	return decompressed, artifactErr
}

// decompressArtifact allocates the exact output size from the gzip trailer and
// verifies the stream to EOF, where compress/gzip checks the CRC32 and length.
func decompressArtifact(src []byte) ([]byte, error) {
	if len(src) < 18 { // minimum gzip header plus trailer
		return nil, errors.New("compressed WASM is truncated")
	}
	size := binary.LittleEndian.Uint32(src[len(src)-4:]) // gzip ISIZE
	if size == 0 || size > maxArtifactBytes {
		return nil, fmt.Errorf("compressed WASM declares %d bytes", size)
	}
	reader, err := gzip.NewReader(bytes.NewReader(src))
	if err != nil {
		return nil, err
	}
	reader.Multistream(false)
	out := make([]byte, size)
	if _, err := io.ReadFull(reader, out); err != nil {
		_ = reader.Close()
		return nil, err
	}
	var extra [1]byte
	if n, err := reader.Read(extra[:]); n != 0 || err != io.EOF {
		_ = reader.Close()
		return nil, errors.New("compressed WASM size mismatch")
	}
	if err := reader.Close(); err != nil {
		return nil, err
	}
	return out, nil
}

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
	artifact, err := loadArtifact()
	if err != nil {
		return nil, fmt.Errorf("decompress embedded WASM: %w", err)
	}
	runtime, cache, err := newRuntime(ctx, memoryPages, cacheDir)
	if err != nil {
		return nil, err
	}
	engine := &Engine{runtime: runtime, cache: cache, memory: make(memoryPool, maxIdleBuffers)}
	engine.module, err = compile(experimental.WithCompilationWorkers(ctx, compileWorkers), runtime, artifact)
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

func compile(ctx context.Context, runtime wazero.Runtime, artifact []byte) (wazero.CompiledModule, error) {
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
