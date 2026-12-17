// Package psychoscript executes JavaScript program bodies using an embedded
// psychoscript interpreter. A [Runtime] shares compiled code across executions;
// each execution has fresh memory and its own [Globals] bindings.
package psychoscript

import (
	"context"
	"encoding/json"
	"encoding/json/jsontext"
	"strconv"
	"sync"
	"sync/atomic"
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

type runControl struct {
	requests   chan suspendRequest
	suspending atomic.Bool
}

type suspendRequest struct {
	maxBytes int
	result   chan suspendResult
}

type suspendResult struct {
	outcome Outcome
	err     error
}

func newRunControl() *runControl {
	return &runControl{requests: make(chan suspendRequest, 1)}
}

// New compiles the embedded interpreter or loads its cached native code.
// A zero [Config] uses defaults, including no disk cache. The context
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

// Execute runs a JavaScript program body in a fresh instance. It is a
// one-shot convenience without a suspension handle; use [Runtime.Program]
// for resumable execution. Pass globals through
// ExecuteOptions{RunOptions: RunOptions{Globals: ...}}.
func (r *Runtime) Execute(ctx context.Context, source string, opts ExecuteOptions) (Result, error) {
	outcome, err := r.runSpec(ctx, runSpec{
		mode:    runSource,
		source:  source,
		globals: opts.Globals,
		options: opts.ProgramOptions,
	}, nil)
	return resultFromOutcome(outcome, err)
}

func resultFromOutcome(outcome Outcome, err error) (Result, error) {
	if outcome.Result != nil {
		return *outcome.Result, err
	}
	return Result{}, err
}

type runMode int

const (
	runSource runMode = iota
	runCompiled
	runResume
)

type runSpec struct {
	mode     runMode
	source   string
	image    *wasm.Image
	snapshot Snapshot
	globals  Globals
	options  ProgramOptions
}

func (r *Runtime) runSpec(ctx context.Context, spec runSpec, control *runControl) (outcome Outcome, err error) {
	if ctx.Err() != nil {
		return Outcome{}, canceled(ctx)
	}
	switch spec.mode {
	case runSource:
		if err := r.validateSource(spec.source); err != nil {
			return Outcome{}, err
		}
	case runResume:
		if len(spec.snapshot) == 0 {
			return Outcome{}, &SnapshotError{Message: "invalid snapshot: empty state"}
		}
	}
	functions, globals, err := spec.globals.snapshot()
	if err != nil {
		return Outcome{}, err
	}
	bindings, err := convertBindings(spec.options.Bindings)
	if err != nil {
		return Outcome{}, err
	}
	ctx, op, err := r.acquire(ctx, functions, globals)
	if err != nil {
		return Outcome{}, err
	}
	defer r.release(op)
	runCtx, cancelRun := context.WithCancel(ctx)

	instance, err := r.engine.Instantiate(runCtx, spec.image)
	if err != nil {
		cancelRun()
		return Outcome{}, wasmError(runCtx, err)
	}
	defer func() {
		cancelRun()
		if closeErr := instance.Close(context.WithoutCancel(ctx)); closeErr != nil && err == nil {
			err = wasmError(ctx, closeErr)
		}
	}()

	limits := r.cfg.guestLimits()
	runID := spec.options.RunID
	if runID == "" {
		runID = strconv.FormatUint(op.id, 10)
	}
	var req wasm.Request
	switch spec.mode {
	case runSource:
		opts := wasm.RunOptions{
			Run:      runID,
			Globals:  op.globals,
			Bindings: bindings,
			Limits:   limits,
		}
		req.Start = &wasm.Start{
			Source:     spec.source,
			RunOptions: opts,
			TypeScript: spec.options.TypeScript,
		}
	case runCompiled:
		opts := wasm.RunOptions{
			Run:      runID,
			Globals:  op.globals,
			Bindings: bindings,
			Limits:   limits,
		}
		req.Run = &opts
	case runResume:
		req.Resume = &wasm.ResumeOptions{
			State:   string(spec.snapshot),
			Globals: op.globals,
			Limits:  limits,
		}
	}
	scheduler := newScheduler(r.cfg, op.functions, r.hostSlots, control)
	result, schedulerErr := scheduler.run(runCtx, instance, req)
	if schedulerErr != nil && result.Result == nil {
		result.Result = &Result{Stats: scheduler.stats}
	}
	return result, schedulerErr
}

type operation struct {
	id        uint64
	cancel    context.CancelFunc
	functions functionSet
	globals   []wasm.Binding
}

// acquire takes the operation deadline, shutdown registration and a run slot.
// Callbacks are already snapshotted before admission.
func (r *Runtime) acquire(ctx context.Context, functions functionSet, globals []wasm.Binding) (context.Context, operation, error) {
	if ctx.Err() != nil {
		return nil, operation{}, canceled(ctx)
	}
	ctx, cancel := context.WithTimeout(ctx, r.cfg.Timeout)
	id, err := r.register(cancel)
	if err != nil {
		cancel()
		return nil, operation{}, err
	}
	select {
	case r.runSlots <- struct{}{}:
		return ctx, operation{id: id, cancel: cancel, functions: functions, globals: globals}, nil
	case <-ctx.Done():
		cancel()
		r.unregister(id)
		return nil, operation{}, canceled(ctx)
	}
}

func (r *Runtime) validateSource(source string) error {
	if len(source) > r.cfg.SourceBytes {
		return fail(Budget, "source limit exceeded")
	}
	if !utf8.ValidString(source) {
		return fail(Compile, "invalid UTF-8 source")
	}
	return nil
}

func convertBindings(bindings map[string]json.RawMessage) (map[string]jsontext.Value, error) {
	if len(bindings) == 0 {
		return nil, nil
	}
	converted := make(map[string]jsontext.Value, len(bindings))
	for name, value := range bindings {
		if !json.Valid(value) {
			return nil, fail(Compile, "invalid binding JSON")
		}
		converted[name] = jsontext.Value(append([]byte(nil), value...))
	}
	return converted, nil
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
