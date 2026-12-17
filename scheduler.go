package psychoscript

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"

	"github.com/gabrielmbmb/psychoscript-go/internal/wasm"
)

// A scheduler belongs to one run. Only that goroutine advances the guest and
// mutates these fields. Workers only send completions.
type scheduler struct {
	cfg            Config
	functions      functionSet
	slots          chan struct{} // shared across all executions on this Runtime
	replies        chan completion
	control        *runControl
	suspending     *atomic.Bool
	pendingSuspend *suspendRequest
	active         map[uint64]wasm.Call

	lastID   uint64 // increasing decimal IDs; gaps are possible for rejected arguments
	batch    *wasm.Replies
	deferred *completion
	queue    []wasm.Call
	running  int
	stats    Stats
}

func newScheduler(cfg Config, functions functionSet, slots chan struct{}, control *runControl) *scheduler {
	suspending := new(atomic.Bool)
	if control != nil {
		suspending = &control.suspending
	}
	return &scheduler{
		cfg:        cfg,
		functions:  functions,
		slots:      slots,
		control:    control,
		suspending: suspending,
		active:     make(map[uint64]wasm.Call),
	}
}

func (s *scheduler) run(ctx context.Context, instance *wasm.Instance, req wasm.Request) (outcome Outcome, err error) {
	defer func() {
		if s.pendingSuspend != nil {
			pending := s.pendingSuspend
			s.pendingSuspend = nil
			pending.result <- suspendResult{outcome: outcome, err: err}
		}
	}()

	for {
		if ctx.Err() != nil {
			return Outcome{}, canceled(ctx)
		}
		s.stats.Exchanges++
		res, exchangeErr := instance.Exchange(ctx, req)
		if exchangeErr != nil {
			return Outcome{}, wasmError(ctx, exchangeErr)
		}
		if ctx.Err() != nil {
			return Outcome{}, canceled(ctx)
		}
		switch res.Status {
		case wasm.Suspended:
			return Outcome{Suspended: &Suspended{State: Snapshot(res.State)}}, nil
		case wasm.Done, wasm.Failed:
			return s.finish(res)
		case wasm.Ready, wasm.Waiting:
			if res.SuspendError != nil && !s.rejectSuspend(res.SuspendError) {
				return Outcome{}, fail(Protocol, "unexpected suspend error")
			}
			if err := s.enqueue(res.Calls); err != nil {
				return Outcome{}, err
			}
			req, err = s.next(ctx, res.Status == wasm.Ready)
			if err != nil {
				return Outcome{}, err
			}
		default:
			return Outcome{}, fail(Protocol, "unexpected execution response")
		}
	}
}

func (s *scheduler) finish(res wasm.Response) (Outcome, error) {
	var result Result
	s.stats.LogsTruncated = res.Truncated
	remaining := s.cfg.LogBytes
	for i, line := range res.Logs {
		if len(line) > remaining {
			s.stats.LogsTruncated = true
			clear(res.Logs[i:])
			break
		}
		remaining -= len(line)
		result.Logs = res.Logs[: i+1 : i+1]
	}
	result.Stats = s.stats
	if res.Error != nil {
		outcome := Outcome{Result: &result}
		if res.Error.Kind == "snapshot" {
			return outcome, &SnapshotError{Message: res.Error.Message}
		}
		return outcome, diagnosticError(res.Error)
	}
	if len(res.Value) > s.cfg.OutputBytes {
		return Outcome{Result: &result}, fail(Budget, "output limit exceeded")
	}
	result.Value = res.Value
	return Outcome{Result: &result}, nil
}

func (s *scheduler) enqueue(calls []wasm.Call) error {
	if len(calls) == 0 {
		return nil
	}
	if s.stats.Calls+len(calls) > s.cfg.MaxCalls {
		return fail(Budget, "total call limit exceeded")
	}
	if s.running+len(s.queue)+len(calls) > s.cfg.MaxPending {
		return fail(Budget, "pending call limit exceeded")
	}

	// Validate the whole frame before mutating scheduler state.
	lastID := s.lastID
	total := 0
	budget := s.cfg.HostBytes - s.stats.HostBytes
	for _, call := range calls {
		fn, ok := s.functions[call.Name]
		if call.ID <= lastID || !ok {
			return fail(Protocol, "duplicate or unauthorized call")
		}
		if !validCallPhase(call.Phase, fn.kind) {
			return fail(Protocol, "invalid host call phase")
		}
		size := len(call.Arg)
		if size > wasm.FrameLimit || size > budget-total {
			return fail(Budget, "host call traffic limit exceeded")
		}
		total += size
		lastID = call.ID
	}

	s.stats.HostBytes += total
	s.stats.Calls += len(calls)
	s.lastID = lastID
	if s.replies == nil {
		s.replies = make(chan completion)
		s.batch = new(wasm.Replies)
	}
	for _, call := range calls {
		s.active[call.ID] = call
	}
	if len(s.queue) == 0 {
		// The decoder owns the slice exclusively; take it over rather
		// than allocating another queue for every sequential callback.
		s.queue = calls
	} else {
		s.queue = append(s.queue, calls...)
	}
	return nil
}

func validCallPhase(phase, kind string) bool {
	if phase == "call" {
		return kind != hostKindDurable
	}
	return kind == hostKindDurable && (phase == "start" || phase == "wait" || phase == "cancel")
}

func (s *scheduler) charge(size int) error {
	if size > wasm.FrameLimit || size > s.cfg.HostBytes-s.stats.HostBytes {
		return fail(Budget, "host call traffic limit exceeded")
	}
	s.stats.HostBytes += size
	return nil
}

// next dispatches work while capacity is available. Always accept replies,
// even when every slot is occupied. Poll only when the guest woke itself.
func (s *scheduler) next(ctx context.Context, ready bool) (wasm.Request, error) {
	for {
		if ctx.Err() != nil {
			return wasm.Request{}, canceled(ctx)
		}
		// Prefer available replies so completed calls leave the active set.
		select {
		case reply := <-s.replies:
			return s.resolve(reply)
		default:
		}
		if s.control != nil && s.pendingSuspend == nil {
			select {
			case request := <-s.control.requests:
				if req, ok := s.acceptSuspend(request); ok {
					return req, nil
				}
				continue
			default:
			}
		}
		if s.deferred != nil {
			next := *s.deferred
			s.deferred = nil
			return s.resolve(next)
		}
		var slot chan struct{} // nil disables dispatch when the queue is empty
		if len(s.queue) > 0 {
			slot = s.slots
		}
		if ready {
			select {
			case slot <- struct{}{}:
				s.launch(ctx)
			case reply := <-s.replies:
				return s.resolve(reply)
			case request := <-s.suspendChannel():
				if req, ok := s.acceptSuspend(request); ok {
					return req, nil
				}
			default:
				return wasm.Request{}, nil // poll
			}
			continue
		}
		if slot == nil && s.running == 0 {
			return wasm.Request{}, fail(Protocol, "waiting without calls")
		}
		select {
		case slot <- struct{}{}:
			s.launch(ctx)
		case reply := <-s.replies:
			return s.resolve(reply)
		case request := <-s.suspendChannel():
			if req, ok := s.acceptSuspend(request); ok {
				return req, nil
			}
			continue
		case <-ctx.Done():
			return wasm.Request{}, canceled(ctx)
		}
	}
}

func (s *scheduler) suspendChannel() <-chan suspendRequest {
	if s.control == nil || s.pendingSuspend != nil {
		return nil
	}
	return s.control.requests
}

func (s *scheduler) acceptSuspend(request suspendRequest) (wasm.Request, bool) {
	if err := s.suspendBlocker(); err != nil {
		request.result <- suspendResult{err: err}
		return wasm.Request{}, false
	}
	pending := request
	s.pendingSuspend = &pending
	if s.suspending != nil {
		s.suspending.Store(true)
	}
	var maxBytes *int
	if pending.maxBytes > 0 {
		value := pending.maxBytes
		maxBytes = &value
	}
	return wasm.Request{Suspend: &wasm.SuspendOptions{MaxBytes: maxBytes}}, true
}

func (s *scheduler) suspendBlocker() error {
	var running []RunningCall
	for _, call := range s.active {
		fn, ok := s.functions[call.Name]
		if !ok {
			continue
		}
		blocked := false
		switch fn.kind {
		case hostKindDurable:
			blocked = call.Phase == "start"
		case hostKindIdempotent:
			blocked = fn.idempotent == nil || !fn.idempotent(json.RawMessage(call.Arg))
		default:
			blocked = true
		}
		if blocked {
			running = append(running, RunningCall{Key: call.Key, Path: call.Name})
		}
	}
	if len(running) == 0 {
		return nil
	}
	slices.SortFunc(running, func(a, b RunningCall) int {
		if order := cmp.Compare(a.Key, b.Key); order != 0 {
			return order
		}
		return cmp.Compare(a.Path, b.Path)
	})
	paths := make([]string, len(running))
	for i, call := range running {
		paths[i] = call.Path
	}
	verb := "is"
	if len(paths) > 1 {
		verb = "are"
	}
	return &SuspendError{
		Message: fmt.Sprintf("The run can't be suspended while %s %s running.", strings.Join(paths, ", "), verb),
		Running: running,
	}
}

func (s *scheduler) rejectSuspend(payload *wasm.SuspendErrorPayload) bool {
	if s.pendingSuspend == nil {
		return false
	}
	pending := s.pendingSuspend
	s.pendingSuspend = nil
	if s.suspending != nil {
		s.suspending.Store(false)
	}
	running := make([]RunningCall, len(payload.Running))
	for i, call := range payload.Running {
		running[i] = RunningCall{Key: call.Key, Path: call.Path}
	}
	pending.result <- suspendResult{err: &SuspendError{Message: payload.Message, Running: running}}
	return true
}

func (s *scheduler) launch(ctx context.Context) {
	call := s.queue[0]
	s.queue[0] = wasm.Call{} // don't retain the argument in the backing array
	s.queue = s.queue[1:]
	s.running++
	go handle(ctx, s.slots, s.replies, s.functions[call.Name], call, s.suspending)
}

type completion struct {
	id          uint64
	value       json.RawMessage // nil rejects the promise
	kind        string
	message     string
	suggestions []string
}

func (c completion) size() int {
	size := len(c.value) + len(c.kind) + len(c.message)
	for _, suggestion := range c.suggestions {
		size += len(suggestion)
	}
	return size
}

// handle deliberately doesn't capture the scheduler or instance: callbacks
// can outlive Execute. The slot stays charged until the callback exits.
func handle(ctx context.Context, slots <-chan struct{}, replies chan<- completion, binding hostFunction, call wasm.Call, suspending *atomic.Bool) {
	defer func() { <-slots }()
	reply := completion{id: call.ID}
	defer func() {
		// Panics, Goexit and ordinary errors produce the same safe rejection.
		// Never send the error or panic payload to the guest.
		_ = recover()
		select {
		case replies <- reply:
		case <-ctx.Done():
		}
	}()
	if ctx.Err() != nil {
		return
	}

	callInfo := Call{Key: call.Key, suspending: suspending}
	durableCall := DurableCall{Call: callInfo, Args: call.Arg}
	var value json.RawMessage
	var err error
	switch call.Phase {
	case "call":
		if binding.kind == hostKindDurable || binding.invoke == nil {
			reply.message = "invalid host call"
			return
		}
		value, err = binding.invoke(ctx, callInfo, call.Arg)
	case "start":
		if binding.kind != hostKindDurable || binding.durable.Start == nil {
			reply.message = "invalid durable start"
			return
		}
		value, err = binding.durable.Start(ctx, callInfo, call.Arg)
	case "wait":
		if binding.kind != hostKindDurable || binding.durable.Wait == nil {
			reply.message = "invalid durable wait"
			return
		}
		value, err = binding.durable.Wait(ctx, durableCall, call.State)
	case "cancel":
		if binding.kind != hostKindDurable || binding.durable.Cancel == nil {
			reply.message = "invalid durable cancel"
			return
		}
		err = binding.durable.Cancel(ctx, durableCall, call.State)
		if err == nil {
			value = json.RawMessage("null")
		}
	default:
		reply.message = "invalid host call phase"
		return
	}
	if err != nil {
		reply.kind, reply.message, reply.suggestions = hostErrorFields(err)
		return
	}
	reply.value = value
}

func hostErrorFields(err error) (kind, message string, suggestions []string) {
	if value, ok := errors.AsType[HostError](err); ok {
		return value.Kind, value.Message, value.Suggestions
	}
	if pointer, ok := errors.AsType[*HostError](err); ok && pointer != nil {
		return pointer.Kind, pointer.Message, pointer.Suggestions
	}
	return "", "", nil
}

// Drain only replies already available. Never wait for a batch to fill.
// A large completion or one that would cross the traffic budget is handled
// first on the next turn, unless the JS program has already finished.
func (s *scheduler) resolve(reply completion) (wasm.Request, error) {
	const maxBatch = 8
	for n := 1; ; n++ {
		s.running--
		delete(s.active, reply.id)
		if err := s.charge(reply.size()); err != nil {
			return wasm.Request{}, err
		}
		if reply.value == nil {
			s.batch.AddError(reply.id, reply.kind, reply.message, reply.suggestions)
		} else {
			s.batch.Add(reply.id, reply.value, s.cfg.Depth)
		}
		if s.running == 0 || n == maxBatch {
			break
		}
		select {
		case next := <-s.replies:
			if !s.batch.Fits(next.size()) || next.size() > s.cfg.HostBytes-s.stats.HostBytes {
				s.deferred = &next
				return s.batch.Request(), nil
			}
			reply = next
		default:
			return s.batch.Request(), nil
		}
	}
	return s.batch.Request(), nil
}
