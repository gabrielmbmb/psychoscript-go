package psychoscript

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/gabrielmbmb/psychoscript-go/internal/wasm"
)

// A scheduler belongs to one Execute goroutine. Only that goroutine advances
// the guest and mutates these fields. Workers only send completions.
type scheduler struct {
	cfg       Config
	functions functionSet
	slots     chan struct{} // shared across all executions on this Runtime
	replies   chan completion

	lastID   uint64 // increasing decimal IDs; gaps are possible for rejected arguments
	batch    *wasm.Replies
	deferred *completion
	queue    []wasm.Call
	running  int
	stats    Stats
}

func newScheduler(cfg Config, functions functionSet, slots chan struct{}) *scheduler {
	return &scheduler{
		cfg:       cfg,
		functions: functions,
		slots:     slots,
	}
}

func (s *scheduler) run(ctx context.Context, instance *wasm.Instance, req wasm.Request) (result Result, err error) {
	defer func() { result.Stats = s.stats }()

	for {
		if ctx.Err() != nil {
			return Result{}, canceled(ctx)
		}
		s.stats.Exchanges++
		res, err := instance.Exchange(ctx, req)
		if err != nil {
			return Result{}, wasmError(ctx, err)
		}
		if ctx.Err() != nil {
			return Result{}, canceled(ctx)
		}
		switch res.Status {
		case wasm.Done, wasm.Failed:
			return s.finish(res)
		case wasm.Ready, wasm.Waiting:
			if err := s.enqueue(res.Calls); err != nil {
				return Result{}, err
			}
			req, err = s.next(ctx, res.Status == wasm.Ready)
			if err != nil {
				return Result{}, err
			}
		default:
			return Result{}, fail(Protocol, "unexpected execution response")
		}
	}
}

func (s *scheduler) finish(res wasm.Response) (Result, error) {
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
	if res.Error != nil {
		return result, diagnosticError(res.Error)
	}
	if len(res.Value) > s.cfg.OutputBytes {
		return result, fail(Budget, "output limit exceeded")
	}
	result.Value = res.Value
	return result, nil
}

func (s *scheduler) enqueue(calls []wasm.Call) error {
	if s.stats.Calls+len(calls) > s.cfg.MaxCalls {
		return fail(Budget, "total call limit exceeded")
	}
	if s.running+len(s.queue)+len(calls) > s.cfg.MaxPending {
		return fail(Budget, "pending call limit exceeded")
	}
	if len(calls) == 0 {
		return nil
	}
	if s.replies == nil {
		s.replies = make(chan completion)
		s.batch = new(wasm.Replies)
	}
	for _, call := range calls {
		// The wire decoder checks the argument's JSON syntax. Permission
		// and ID uniqueness are properties of the run, not the frame.
		if call.ID <= s.lastID || s.functions[call.Name] == nil {
			return fail(Protocol, "duplicate or unauthorized call")
		}
		if err := s.charge(len(call.Arg)); err != nil {
			return err
		}
		s.lastID = call.ID
		s.stats.Calls++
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
		case <-ctx.Done():
			return wasm.Request{}, canceled(ctx)
		}
	}
}

func (s *scheduler) launch(ctx context.Context) {
	call := s.queue[0]
	s.queue[0] = wasm.Call{} // don't retain the argument in the backing array
	s.queue = s.queue[1:]
	s.running++
	go handle(ctx, s.slots, s.replies, s.functions[call.Name], call)
}

type completion struct {
	id      uint64
	value   json.RawMessage // nil rejects the promise
	message string          // visible HostError message for a rejection
}

func (c completion) size() int {
	if c.value != nil {
		return len(c.value)
	}
	return len(c.message)
}

// handle deliberately doesn't capture the scheduler or instance: callbacks
// can outlive Execute. The slot stays charged until the callback exits.
func handle(ctx context.Context, slots <-chan struct{}, replies chan<- completion, fn Function, call wasm.Call) {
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
	if value, err := fn(ctx, call.Arg); err == nil {
		reply.value = value
	} else {
		reply.message = hostErrorMessage(err)
	}
}

func hostErrorMessage(err error) string {
	if value, ok := errors.AsType[HostError](err); ok {
		return value.Message
	}
	if pointer, ok := errors.AsType[*HostError](err); ok && pointer != nil {
		return pointer.Message
	}
	return ""
}

// Drain only replies already available. Never wait for a batch to fill.
// A large completion or one that would cross the traffic budget is handled
// first on the next turn, unless the JS program has already finished.
func (s *scheduler) resolve(reply completion) (wasm.Request, error) {
	const maxBatch = 8
	for n := 1; ; n++ {
		s.running--
		if err := s.charge(reply.size()); err != nil {
			return wasm.Request{}, err
		}
		if reply.value == nil {
			s.batch.AddError(reply.id, reply.message)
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
