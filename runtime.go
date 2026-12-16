// Package psychoscript executes JavaScript program bodies using an embedded
// psychoscript interpreter. A [Runtime] shares compiled code across executions;
// each execution has fresh memory and its own [Globals] bindings.
package psychoscript

import (
	"context"
	"encoding/json"
	"strconv"
	"sync"
	"unicode/utf8"

	"github.com/gabrielmbmb/psychoscript-go/internal/wasm"
)

// Result contains the final JSON value, console output and resource counts.
// A failed execution may still return logs and statistics.
type Result struct {
	Value json.RawMessage
	Logs  []string
	Stats Stats
}

// Stats records work across all exchanges in one execution.
type Stats struct {
	Calls         int // Host calls received, including queued calls.
	HostBytes     int // Cumulative argument and reply bytes.
	Exchanges     int // Round trips to the interpreter.
	LogsTruncated bool
}

// Runtime owns one compiled interpreter. Create it with [New], reuse it
// across goroutines, and call [Runtime.Close] when finished. Do not copy it.
type Runtime struct {
	cfg       Config
	engine    *wasm.Engine
	runSlots  chan struct{}
	hostSlots chan struct{}

	// Registration and shutdown are serialized. A nil map closes admission
	// permanently, so no WaitGroup.Add can race with the shutdown wait.
	mu     sync.Mutex
	nextID uint64
	active map[uint64]context.CancelFunc
	runs   sync.WaitGroup

	closed   chan struct{}
	closeErr error // published by closing closed
}

// New compiles the embedded interpreter or loads its cached native code.
// A zero [Config] uses the defaults, including no disk cache. The context
// controls initialization only, not subsequent executions.
func New(ctx context.Context, cfg Config) (*Runtime, error) {
	if err := cfg.normalize(); err != nil {
		return nil, err
	}
	if ctx.Err() != nil {
		return nil, canceled(ctx)
	}
	engine, err := wasm.NewEngine(ctx, cfg.MemoryPages, cfg.CompileWorkers, cfg.CompilationCacheDir)
	if err != nil {
		return nil, wasmError(ctx, err)
	}
	return &Runtime{
		cfg:       cfg,
		engine:    engine,
		runSlots:  make(chan struct{}, cfg.MaxConcurrent),
		hostSlots: make(chan struct{}, cfg.MaxParallel),
		active:    make(map[uint64]context.CancelFunc),
		closed:    make(chan struct{}),
	}, nil
}

// Execute runs a JavaScript program body in a fresh instance. Entries in
// globals are exposed as JavaScript globals, with nested [Namespace] values
// becoming objects of callbacks. Pass nil for no host globals. Do not mutate
// the maps during the initial copy. The deadline includes waiting for
// admission and host calls.
func (r *Runtime) Execute(ctx context.Context, source string, globals Globals) (Result, error) {
	return r.execute(ctx, source, nil, globals)
}

// execute owns the instance until it is discarded, even on a trap.
func (r *Runtime) execute(ctx context.Context, source string, image *wasm.Image, globals Globals) (result Result, err error) {
	ctx, op, err := r.admit(ctx, source, globals)
	if err != nil {
		return Result{}, err
	}
	defer r.release(op)

	instance, err := r.engine.Instantiate(ctx, image)
	if err != nil {
		return Result{}, wasmError(ctx, err)
	}
	defer func() {
		if closeErr := instance.Close(ctx); closeErr != nil && err == nil {
			err = wasmError(ctx, closeErr)
		}
	}()

	opts := wasm.RunOptions{
		Run:     strconv.FormatUint(op.id, 10),
		Globals: op.globals,
		Limits:  r.cfg.guestLimits(),
	}
	var req wasm.Request
	if image == nil {
		req.Start = &wasm.Start{Source: source, RunOptions: opts}
	} else {
		req.Run = &opts
	}
	scheduler := newScheduler(r.cfg, op.functions, r.hostSlots)
	return scheduler.run(ctx, instance, req)
}

type operation struct {
	id        uint64
	cancel    context.CancelFunc
	functions functionSet
	globals   []wasm.Binding
}

// Compile and both execution paths share deadlines, shutdown registration
// and the same finite pool of slots. Snapshot callbacks before queueing.
func (r *Runtime) admit(ctx context.Context, source string, globals Globals) (context.Context, operation, error) {
	ctx, cancel := context.WithTimeout(ctx, r.cfg.Timeout)
	id, err := r.register(cancel)
	if err != nil {
		cancel()
		return nil, operation{}, err
	}
	registry, bindings, err := r.validate(ctx, source, globals)
	if err == nil {
		select {
		case r.runSlots <- struct{}{}:
			return ctx, operation{id: id, cancel: cancel, functions: registry, globals: bindings}, nil
		case <-ctx.Done():
			err = canceled(ctx)
		}
	}
	cancel()
	r.unregister(id)
	return nil, operation{}, err
}

func (r *Runtime) validate(ctx context.Context, source string, globals Globals) (functionSet, []wasm.Binding, error) {
	if ctx.Err() != nil {
		return nil, nil, canceled(ctx)
	}
	if len(source) > r.cfg.SourceBytes {
		return nil, nil, fail(Budget, "source limit exceeded")
	}
	if !utf8.ValidString(source) {
		return nil, nil, fail(Compile, "invalid UTF-8 source")
	}
	return globals.snapshot()
}

func (r *Runtime) release(op operation) {
	<-r.runSlots
	op.cancel()
	r.unregister(op.id)
}

func (r *Runtime) register(cancel context.CancelFunc) (uint64, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.active == nil {
		return 0, ErrClosed
	}
	r.nextID++
	r.active[r.nextID] = cancel
	r.runs.Add(1)
	return r.nextID, nil
}

func (r *Runtime) unregister(id uint64) {
	r.mu.Lock()
	delete(r.active, id)
	r.mu.Unlock()
	r.runs.Done()
}

// Close rejects new work and cancels active and queued compilations and executions.
// It waits for their instances to close, not for uncooperative Go handlers.
// A context timeout stops waiting, not shutdown. Close is safe to repeat.
func (r *Runtime) Close(ctx context.Context) error {
	r.mu.Lock()
	active := r.active
	r.active = nil
	r.mu.Unlock()

	// Only the first closer takes ownership of the detached map. No
	// cancellation or engine work needs to run under the registration lock.
	if active != nil {
		for _, cancel := range active {
			cancel()
		}
		go func() {
			r.runs.Wait()
			r.closeErr = r.engine.Close(context.Background())
			r.engine = nil // release module metadata and cached memory even if Runtime is retained
			close(r.closed)
		}()
	}
	select {
	case <-r.closed:
		return r.closeErr
	case <-ctx.Done():
		return ctx.Err()
	}
}
