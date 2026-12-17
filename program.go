package psychoscript

import (
	"context"
	"encoding/json"
	"errors"
	"sync"

	"github.com/gabrielmbmb/psychoscript-go/internal/wasm"
)

// CompileOptions configures [Runtime.Compile].
type CompileOptions struct {
	// TypeScript enables upstream's erasable TypeScript mode.
	TypeScript bool
}

// ProgramOptions configures a [Program].
type ProgramOptions struct {
	// TypeScript enables upstream's erasable TypeScript mode for source programs.
	TypeScript bool
	// Bindings are read-only JSON values bound in the program's outer scope.
	Bindings map[string]json.RawMessage
	// RunID names this run's host call keys. Empty uses the execution id.
	RunID string
}

// RunOptions configures one [Program.Run].
type RunOptions struct {
	// Globals are the host bindings for this run.
	Globals Globals
}

// ExecuteOptions configures [Runtime.Execute] and [Script.Execute].
type ExecuteOptions struct {
	ProgramOptions
	RunOptions
}

// SuspendOptions configures [Program.Suspend].
type SuspendOptions struct {
	// MaxBytes caps the serialized snapshot size. Zero uses the bridge's
	// maximum (currently one third of the 1 MiB ABI frame); larger values are
	// capped to that maximum.
	MaxBytes int
}

// Snapshot is opaque, build-pinned serialized execution state.
type Snapshot []byte

// Suspended is the state of a suspended run.
type Suspended struct {
	State Snapshot
}

// Outcome is the result of [Program.Run] or [Program.Suspend]. When err is
// nil, exactly one of Result or Suspended is non-nil.
type Outcome struct {
	Result    *Result
	Suspended *Suspended
}

// RunningCall identifies a host call that prevented suspension.
type RunningCall struct {
	Key  string
	Path string
}

// SuspendError reports that a run could not be suspended and continues running.
type SuspendError struct {
	Message string
	Running []RunningCall
}

func (e *SuspendError) Error() string { return e.Message }

// SnapshotError reports invalid, incompatible, or unrestorable snapshot state.
type SnapshotError struct {
	Message string
}

func (e *SnapshotError) Error() string { return e.Message }

// Script is an immutable JavaScript program compiled by [Runtime.Compile].
// It can be executed repeatedly while its runtime is open.
type Script struct {
	runtime *Runtime
	image   *wasm.Image
}

// Execute runs the compiled script with a fresh run.
func (s *Script) Execute(ctx context.Context, opts ExecuteOptions) (Result, error) {
	if s == nil || s.runtime == nil {
		return Result{}, fail(Compile, "uninitialized script")
	}
	outcome, err := s.runtime.runSpec(ctx, runSpec{
		mode:    runCompiled,
		image:   s.image,
		globals: opts.Globals,
		options: opts.ProgramOptions,
	}, nil)
	return resultFromOutcome(outcome, err)
}

// Program returns a lazy one-run [Program] using this compiled script.
func (s *Script) Program(opts ProgramOptions) *Program {
	var rt *Runtime
	if s != nil {
		rt = s.runtime
	}
	return newProgram(rt, runCompiled, "", s, nil, opts)
}

// SizeBytes reports the retained script image size for cache budgeting.
func (s *Script) SizeBytes() int {
	if s == nil || s.image == nil {
		return 0
	}
	return s.image.Size()
}

// Program is a lazy one-run handle for source, a compiled [Script], or a
// restored [Snapshot]. Use [Program.Run] to run it and [Program.Suspend] to
// snapshot it concurrently.
type Program struct {
	runtime  *Runtime
	mode     runMode
	source   string
	script   *Script
	snapshot Snapshot
	options  ProgramOptions

	mu        sync.Mutex
	started   chan struct{}
	done      chan struct{}
	runCalled bool
	control   *runControl
	outcome   Outcome
	runErr    error
	suspendMu sync.Mutex
}

func newProgram(runtime *Runtime, mode runMode, source string, script *Script, snapshot Snapshot, options ProgramOptions) *Program {
	return &Program{
		runtime:  runtime,
		mode:     mode,
		source:   source,
		script:   script,
		snapshot: snapshot,
		options:  options,
		started:  make(chan struct{}),
		done:     make(chan struct{}),
	}
}

// Program returns a lazy one-run program for source. Nothing runs until Run.
func (r *Runtime) Program(source string, opts ProgramOptions) *Program {
	return newProgram(r, runSource, source, nil, nil, opts)
}

// Resume returns a lazy one-run program restored from a snapshot. State and
// globals are checked when Run starts; failures are returned as [*SnapshotError].
func (r *Runtime) Resume(snapshot Snapshot) *Program {
	return newProgram(r, runResume, "", nil, snapshot, ProgramOptions{})
}

// Run runs the program once until it returns, fails, or is suspended.
// Calling Run a second time returns an error.
func (p *Program) Run(ctx context.Context, opts RunOptions) (Outcome, error) {
	if p == nil || p.runtime == nil {
		return Outcome{}, fail(Compile, "uninitialized program")
	}
	p.mu.Lock()
	if p.runCalled {
		p.mu.Unlock()
		return Outcome{}, errors.New("psychoscript: a program runs once")
	}
	p.runCalled = true
	control := newRunControl()
	p.control = control
	close(p.started)
	p.mu.Unlock()

	outcome, err := p.runtime.runSpec(ctx, p.runSpec(opts), control)

	p.mu.Lock()
	p.outcome = outcome
	p.runErr = err
	p.control = nil
	close(p.done)
	p.mu.Unlock()
	return outcome, err
}

// Suspend requests a snapshot at the next safe point and waits for it. It is
// safe to call concurrently with Run. On success, both Run and Suspend return
// a suspended Outcome. A returned [*SuspendError] leaves the run running.
func (p *Program) Suspend(ctx context.Context, opts SuspendOptions) (Outcome, error) {
	if p == nil || p.runtime == nil {
		return Outcome{}, fail(Compile, "uninitialized program")
	}
	if opts.MaxBytes < 0 {
		return Outcome{}, errors.New("psychoscript: negative suspend max bytes")
	}
	p.suspendMu.Lock()
	defer p.suspendMu.Unlock()

	select {
	case <-p.started:
	case <-p.done:
		return p.final()
	case <-ctx.Done():
		return Outcome{}, ctx.Err()
	}
	select {
	case <-p.done:
		return p.final()
	default:
	}

	p.mu.Lock()
	control := p.control
	done := p.done
	p.mu.Unlock()
	if control == nil {
		return p.final()
	}

	request := suspendRequest{
		maxBytes: opts.MaxBytes,
		result:   make(chan suspendResult, 1),
	}
	select {
	case control.requests <- request:
	case <-done:
		return p.final()
	case <-ctx.Done():
		return Outcome{}, ctx.Err()
	}
	select {
	case result := <-request.result:
		return result.outcome, result.err
	case <-done:
		return p.final()
	}
}

func (p *Program) runSpec(opts RunOptions) runSpec {
	switch p.mode {
	case runResume:
		return runSpec{mode: runResume, snapshot: p.snapshot, globals: opts.Globals}
	case runCompiled:
		return runSpec{mode: runCompiled, image: p.script.image, globals: opts.Globals, options: p.options}
	default:
		return runSpec{mode: runSource, source: p.source, globals: opts.Globals, options: p.options}
	}
}

func (p *Program) final() (Outcome, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.outcome, p.runErr
}

// Compile parses and compiles a JavaScript program body without running it.
// It uses the runtime's timeout, concurrency, source and WASM memory limits.
func (r *Runtime) Compile(ctx context.Context, source string, opts CompileOptions) (*Script, error) {
	if err := r.validateSource(source); err != nil {
		return nil, err
	}
	ctx, op, err := r.acquire(ctx, nil, nil)
	if err != nil {
		return nil, err
	}
	defer r.release(op)
	image, diagnostic, err := r.engine.Compile(ctx, source, r.cfg.SourceBytes, opts.TypeScript)
	if ctx.Err() != nil {
		return nil, canceled(ctx)
	}
	if err != nil {
		return nil, wasmError(ctx, err)
	}
	if diagnostic != nil {
		return nil, diagnosticError(diagnostic)
	}
	return &Script{runtime: r, image: image}, nil
}
