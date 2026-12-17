package wasm

import (
	"bytes"
	"context"
	"fmt"

	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/api"
	"github.com/tetratelabs/wazero/experimental"
)

func (e *Engine) Compile(ctx context.Context, source string, limit int, typescript bool) (*Image, *Diagnostic, error) {
	return e.prepare(ctx, &compileRequest{Source: source, MaxSourceBytes: limit, TypeScript: typescript})
}

// prepare runs in a private module with deterministic WASI defaults and no
// host bindings. A nil request is the one-time bootstrap during NewEngine.
func (e *Engine) prepare(ctx context.Context, req *compileRequest) (image *Image, diagnostic *Diagnostic, err error) {
	ctx = experimental.WithMemoryAllocator(ctx, e.memory)
	cfg := wazero.NewModuleConfig().WithName("").WithStartFunctions("_initialize")
	mod, err := e.runtime.InstantiateModule(ctx, e.module, cfg)
	if err != nil {
		return nil, nil, err
	}
	defer func() {
		if closeErr := mod.Close(ctx); err == nil && closeErr != nil {
			image, diagnostic, err = nil, nil, closeErr
		}
	}()

	// First locate the suffix that differs from a fresh module. Check even
	// pages before the built-ins, in case the compiler wrote to them.
	sp := mod.ExportedGlobal("__stack_pointer")
	mem := mod.Memory()
	initial := mem.Size()
	if sp == nil || sp.Type() != api.ValueTypeI32 || sp.Get() == 0 || sp.Get() >= uint64(initial) {
		return nil, nil, fmt.Errorf("%w: invalid stack boundary", ErrProtocol)
	}
	start := uint32(sp.Get())
	before, ok := mem.Read(start, initial-start)
	if !ok {
		return nil, nil, ErrProtocol
	}
	var original []byte
	var input region
	if req == nil {
		original = bytes.Clone(before)
		input, err = bootstrap(ctx, mod)
	} else {
		e.pristineOnce.Do(func() { e.pristine = bytes.Clone(before) })
		original = e.pristine
		input, diagnostic, err = e.compileProgram(ctx, mod, req)
	}
	if err != nil || diagnostic != nil {
		return nil, diagnostic, err
	}
	if ctx.Err() != nil {
		return nil, nil, ctx.Err()
	}
	size := mem.Size()
	if size < initial || sp.Get() != uint64(start) || !input.valid() || input.ptr < start || input.end() > uint64(size) {
		return nil, nil, fmt.Errorf("%w: invalid prepared state", ErrProtocol)
	}
	after, ok := mem.Read(start, size-start)
	if !ok {
		return nil, nil, ErrProtocol
	}
	// Never copy the stack or unchanged read-only data pages.
	for len(original) >= pageSize && bytes.Equal(original[:pageSize], after[:pageSize]) {
		start += pageSize
		original = original[pageSize:]
		after = after[pageSize:]
	}
	image = &Image{offset: start, extraPages: (size - initial) / pageSize, input: input}
	image.capture(after, e.image) // nil base during bootstrap
	return image, nil, nil
}

func bootstrap(ctx context.Context, mod api.Module) (region, error) {
	version, err := mod.ExportedFunction("ps_abi_version").Call(ctx)
	if err != nil {
		return region{}, err
	}
	if version[0] != 6 {
		return region{}, fmt.Errorf("%w: unsupported ABI version %d", ErrProtocol, version[0])
	}
	result, err := mod.ExportedFunction("ps_bootstrap").Call(ctx)
	if err != nil {
		return region{}, err
	}
	return unpack(result[0]), nil
}

func (e *Engine) compileProgram(ctx context.Context, mod api.Module, req *compileRequest) (region, *Diagnostic, error) {
	instance, err := e.install(mod, e.image)
	if err != nil {
		return region{}, nil, err
	}
	response, err := instance.Exchange(ctx, Request{compile: req})
	if err != nil {
		return region{}, nil, err
	}
	switch response.Status {
	case compiled:
		return instance.input, nil, nil
	case Failed:
		return region{}, response.Error, nil
	default:
		return region{}, nil, fmt.Errorf("%w: unexpected compile response", ErrProtocol)
	}
}

func (e *Engine) install(mod api.Module, b *Image) (*Instance, error) {
	mem := mod.Memory()
	if _, ok := mem.Grow(b.extraPages); !ok || !b.restore(mem, e.image) {
		return nil, fmt.Errorf("%w: cannot install prepared image", ErrProtocol)
	}
	return &Instance{
		module:   mod,
		exchange: mod.ExportedFunction("ps_exchange"),
		input:    b.input,
	}, nil
}
