package psychoscript

import (
	"context"

	"github.com/gabrielmbmb/psychoscript-go/internal/wasm"
)

// Program is an immutable JavaScript program compiled by [Runtime.Compile].
// It may be executed concurrently, but only while its runtime is open.
// It retains source and compiler data, never a live instance or callbacks.
// Drop all references to release it for GC. The runtime keeps no cache.
type Program struct {
	runtime *Runtime
	image   *wasm.Image
}

// Compile parses and compiles a JavaScript program body without running it.
// It uses the runtime's timeout, concurrency, source and WASM memory limits.
// Dynamic errors and some unsupported syntax are reported at execution time.
func (r *Runtime) Compile(ctx context.Context, source string) (*Program, error) {
	ctx, op, err := r.admit(ctx, source, nil)
	if err != nil {
		return nil, err
	}
	defer r.release(op)
	image, diagnostic, err := r.engine.Compile(ctx, source, r.cfg.SourceBytes)
	if ctx.Err() != nil {
		return nil, canceled(ctx)
	}
	if err != nil {
		return nil, wasmError(ctx, err)
	}
	if diagnostic != nil {
		return nil, diagnosticError(diagnostic)
	}
	return &Program{runtime: r, image: image}, nil
}

// Execute runs the program in a fresh instance with this call's functions
// and budgets. It has the same callback semantics as [Runtime.Execute].
func (p *Program) Execute(ctx context.Context, functions Functions) (Result, error) {
	if p == nil || p.runtime == nil {
		return Result{}, fail(Compile, "uninitialized program")
	}
	return p.runtime.execute(ctx, "", p.image, functions)
}

// SizeBytes reports the retained program image size for cache budgeting.
// This counts stored linear-memory bytes, excluding Go metadata, the shared
// built-ins and runtime, and live execution memory.
func (p *Program) SizeBytes() int {
	if p == nil || p.image == nil {
		return 0
	}
	return p.image.Size()
}
