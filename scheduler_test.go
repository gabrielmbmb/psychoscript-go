package psychoscript

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/gabrielmbmb/psychoscript-go/internal/wasm"
)

func TestSchedulerPermissions(t *testing.T) {
	cfg := Config{MaxCalls: 8, MaxPending: 8, HostBytes: 128}
	s := newScheduler(cfg, functionSet{"f": hostFunction{invoke: echo}}, nil, nil)
	call := wasm.Call{ID: 1, Name: "f", Key: "run:1", Phase: "call", Arg: json.RawMessage("1")}
	if err := s.enqueue([]wasm.Call{call}); err != nil {
		t.Fatal(err)
	}
	expectKind(t, s.enqueue([]wasm.Call{call}), Protocol)
	call.ID = 2
	call.Name = "denied"
	expectKind(t, s.enqueue([]wasm.Call{call}), Protocol)
}

func TestReadyReplies(t *testing.T) {
	// Preload only the completions that are immediately available. No call
	// should wait for a later completion or send a partial oversized batch.
	const n = 10
	s := newScheduler(Config{HostBytes: 2 * wasm.FrameLimit, Depth: 32}, nil, nil, nil)
	s.batch = new(wasm.Replies)
	s.replies = make(chan completion, n)
	s.running = n
	for i := range n {
		s.replies <- completion{id: uint64(i + 1), value: json.RawMessage("1")}
	}
	for _, left := range []int{2, 0} {
		if _, err := s.next(t.Context(), false); err != nil || s.running != left {
			t.Fatalf("remaining %d, want %d: %v", s.running, left, err)
		}
	}
	if s.stats.HostBytes != n {
		t.Fatal(s.stats)
	}
	big := bytes.Repeat([]byte("1 "), wasm.FrameLimit/4)
	// Keep each value a single valid JSON string.
	big[0], big[len(big)-1] = '"', '"'
	s.running = 2
	for _, id := range []uint64{11, 12} {
		s.replies <- completion{id: id, value: big}
	}
	if _, err := s.next(t.Context(), false); err != nil || s.deferred == nil || s.deferred.id != 12 || s.running != 1 {
		t.Fatalf("split: %v, %v", s.deferred != nil, err)
	}
	if _, err := s.next(t.Context(), false); err != nil || s.deferred != nil || s.running != 0 || s.stats.HostBytes != n+2*len(big) {
		t.Fatalf("deferred: %+v, %v", s.stats, err)
	}
}

func TestDeferredReplyBudget(t *testing.T) {
	s := newScheduler(Config{HostBytes: 1, Depth: 32}, nil, nil, nil)
	s.batch = new(wasm.Replies)
	s.replies = make(chan completion, 2)
	s.running = 2
	s.replies <- completion{id: 1, value: json.RawMessage("1")}
	s.replies <- completion{id: 2, value: json.RawMessage("2")}
	if _, err := s.next(t.Context(), false); err != nil || s.stats.HostBytes != 1 {
		t.Fatalf("first: %+v, %v", s.stats, err)
	}
	_, err := s.next(t.Context(), false)
	expectKind(t, err, Budget)
}

func TestSchedulerNoWakeSource(t *testing.T) {
	s := newScheduler(Config{}, nil, nil, nil)
	_, err := s.next(t.Context(), false)
	expectKind(t, err, Protocol)
}

// Both handlers must enter before either can finish. The second promise
// must then settle and start a third call before the first can return.
func testReverse(t *testing.T, r *Runtime) {
	both := make(chan string, 2)
	release, third := make(chan struct{}), make(chan struct{})
	fn := func(ctx context.Context, _ Call, arg json.RawMessage) (json.RawMessage, error) {
		wait := release
		switch string(arg) {
		case "1":
			wait = third
		case "3":
			close(third)
			return arg, nil
		}
		both <- string(arg)
		select {
		case <-wait:
			return arg, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}

	const source = `return await Promise.all([
        f(1),
        f(2).then(async v => { await f(3); return v })
    ])`
	functions := Globals{"f": fn}
	done := make(chan error, 1)
	go func() {
		result, err := r.Execute(t.Context(), source, execOpts(functions))
		if err == nil && string(result.Value) != "[1,2]" {
			err = fmt.Errorf("unexpected result order: %s", result.Value)
		}
		done <- err
	}()

	first, second := receive(t, both), receive(t, both)
	if first == second {
		t.Fatal("duplicate call")
	}
	delete(functions, "f") // The third call must still find the snapshotted function.
	close(release)
	if err := receive(t, done); err != nil {
		t.Fatal(err)
	}
}

func testLoserCleanup(t *testing.T, r *Runtime) {
	for _, source := range []string{
		`return await Promise.race([slow(0), fast(42)])`,
		`slow(0); return await fast(42)`,
	} {
		started, stopped := make(chan struct{}), make(chan struct{})
		functions := Globals{
			"slow": func(ctx context.Context, _ Call, _ json.RawMessage) (json.RawMessage, error) {
				close(started)
				<-ctx.Done()
				close(stopped)
				return nil, ctx.Err()
			},
			"fast": func(ctx context.Context, _ Call, arg json.RawMessage) (json.RawMessage, error) {
				select {
				case <-started:
					return arg, nil
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			},
		}
		expect(t, r, source, functions, "42")
		receive(t, stopped)
	}
}
