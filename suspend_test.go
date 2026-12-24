package psychoscript

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type outcomeResult struct {
	outcome Outcome
	err     error
}

func TestProgramOutcomeAndOneShot(t *testing.T) {
	r := newRuntime(t, Config{})
	p := r.Program("return 6*7", ProgramOptions{})
	outcome, err := p.Run(t.Context(), RunOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if outcome.Result == nil || string(outcome.Result.Value) != "42" || outcome.Suspended != nil {
		t.Fatalf("unexpected outcome: %+v", outcome)
	}
	if _, err := p.Run(t.Context(), RunOptions{}); err == nil {
		t.Fatal("second Run succeeded")
	}
	ended, err := p.Suspend(t.Context(), SuspendOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if ended.Result == nil || string(ended.Result.Value) != "42" || ended.Suspended != nil {
		t.Fatalf("Suspend after completion = %+v", ended)
	}
}

func TestProgramSuspendBeforeRun(t *testing.T) {
	r := newRuntime(t, Config{})
	p := r.Program("return 1", ProgramOptions{})
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	if _, err := p.Suspend(ctx, SuspendOptions{}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Suspend before Run error = %v", err)
	}
	if outcome, err := p.Run(t.Context(), RunOptions{}); err != nil || outcome.Result == nil || string(outcome.Result.Value) != "1" {
		t.Fatalf("Run after canceled Suspend = %+v, %v", outcome, err)
	}
}

func TestProgramSuspendDuringCPU(t *testing.T) {
	r := newRuntime(t, Config{Timeout: 10 * time.Second})
	p := r.Program("while (true) {}", ProgramOptions{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		if _, err := p.Run(t.Context(), RunOptions{}); err != nil {
			t.Errorf("Run() error = %v", err)
		}
	}()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if _, err := p.Suspend(ctx, SuspendOptions{MaxBytes: 1}); err == nil {
		t.Fatal("Suspend with MaxBytes=1 succeeded")
	} else if _, ok := errors.AsType[*SuspendError](err); !ok {
		t.Fatalf("Suspend MaxBytes error = %v, want *SuspendError", err)
	}
	outcome, err := p.Suspend(ctx, SuspendOptions{})
	if err != nil {
		t.Fatalf("Suspend() error = %v", err)
	}
	if outcome.Suspended == nil || len(outcome.Suspended.State) == 0 {
		t.Fatalf("unexpected outcome: %+v", outcome)
	}
	<-done
}

func TestProgramConcurrentSuspend(t *testing.T) {
	r := newRuntime(t, Config{Timeout: 10 * time.Second})
	p := r.Program("while (true) {}", ProgramOptions{})
	done := make(chan outcomeResult, 1)
	go func() {
		outcome, err := p.Run(t.Context(), RunOptions{})
		done <- outcomeResult{outcome, err}
	}()

	results := make(chan outcomeResult, 2)
	for range 2 {
		go func() {
			outcome, err := p.Suspend(t.Context(), SuspendOptions{})
			results <- outcomeResult{outcome, err}
		}()
	}
	for range 2 {
		result := receive(t, results)
		if result.err != nil || result.outcome.Suspended == nil || len(result.outcome.Suspended.State) == 0 {
			t.Fatalf("concurrent Suspend outcome = %+v, %v", result.outcome, result.err)
		}
	}
	run := receive(t, done)
	if run.err != nil || run.outcome.Suspended == nil {
		t.Fatalf("Run outcome = %+v, %v", run.outcome, run.err)
	}
}

func TestProgramSuspendIdempotentAndResume(t *testing.T) {
	var mu sync.Mutex
	var calls int
	var keys []string
	entered := make(chan struct{})
	var sawSuspending atomic.Bool
	wait := IdempotentFunction{
		Idempotent: func(json.RawMessage) bool { return true },
		Invoke: func(ctx context.Context, call Call, args json.RawMessage) (json.RawMessage, error) {
			mu.Lock()
			calls++
			n := calls
			keys = append(keys, call.Key)
			mu.Unlock()
			if n == 1 {
				if call.Suspending() {
					return nil, errors.New("suspending before request")
				}
				close(entered)
				<-ctx.Done()
				sawSuspending.Store(call.Suspending())
				return nil, ctx.Err()
			}
			return json.RawMessage(`"ok"`), nil
		},
	}
	globals := Globals{"waitFor": wait}

	r := newRuntime(t, Config{})
	p := r.Program("return await waitFor(1)", ProgramOptions{RunID: "run-1"})
	type runResult struct {
		outcome Outcome
		err     error
	}
	done := make(chan runResult, 1)
	go func() {
		outcome, err := p.Run(t.Context(), RunOptions{Globals: globals})
		done <- runResult{outcome, err}
	}()
	receive(t, entered)
	suspended, err := p.Suspend(t.Context(), SuspendOptions{})
	if err != nil {
		t.Fatalf("Suspend() error = %v", err)
	}
	if suspended.Suspended == nil || len(suspended.Suspended.State) == 0 {
		t.Fatalf("unexpected suspend outcome: %+v", suspended)
	}
	run := receive(t, done)
	if run.err != nil || run.outcome.Suspended == nil {
		t.Fatalf("Run after suspend = %+v, %v", run.outcome, run.err)
	}

	mu.Lock()
	if calls != 1 || len(keys) != 1 || !strings.HasPrefix(keys[0], "run-1:") {
		t.Fatalf("first call calls=%d keys=%v", calls, keys)
	}
	mu.Unlock()

	wrong := newRuntime(t, Config{})
	if _, err := wrong.Resume(suspended.Suspended.State).Run(t.Context(), RunOptions{Globals: Globals{"other": echo}}); err == nil {
		t.Fatal("resumed with mismatched globals")
	} else if _, ok := errors.AsType[*SnapshotError](err); !ok {
		t.Fatalf("mismatched globals error = %v, want *SnapshotError", err)
	}

	other := newRuntime(t, Config{})
	resumed := other.Resume(suspended.Suspended.State)
	result, err := resumed.Run(t.Context(), RunOptions{Globals: globals})
	if err != nil {
		t.Fatalf("resumed Run() error = %v", err)
	}
	if result.Result == nil || string(result.Result.Value) != `"ok"` {
		t.Fatalf("resumed outcome = %+v", result)
	}
	mu.Lock()
	defer mu.Unlock()
	if calls != 2 || len(keys) != 2 || keys[0] != keys[1] {
		t.Fatalf("resumed call calls=%d keys=%v", calls, keys)
	}
	if !sawSuspending.Load() {
		t.Fatal("Call.Suspending was false when the suspended callback was canceled")
	}
}

func TestProgramSuspendErrorLeavesRunRunning(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	block := func(ctx context.Context, _ Call, _ json.RawMessage) (json.RawMessage, error) {
		close(entered)
		select {
		case <-release:
			return json.RawMessage(`"done"`), nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	globals := Globals{"block": Function(block)}

	r := newRuntime(t, Config{})
	p := r.Program("return await block(1)", ProgramOptions{})
	type runResult struct {
		outcome Outcome
		err     error
	}
	done := make(chan runResult, 1)
	go func() {
		outcome, err := p.Run(t.Context(), RunOptions{Globals: globals})
		done <- runResult{outcome, err}
	}()
	receive(t, entered)

	outcome, err := p.Suspend(t.Context(), SuspendOptions{})
	if err == nil {
		t.Fatalf("Suspend() = %+v, want error", outcome)
	}
	suspendErr, ok := errors.AsType[*SuspendError](err)
	if !ok || len(suspendErr.Running) != 1 || suspendErr.Running[0].Path != "block" || suspendErr.Running[0].Key == "" {
		t.Fatalf("Suspend() error = %#v", err)
	}
	select {
	case result := <-done:
		t.Fatalf("Run ended during refused suspend: %+v", result)
	default:
	}
	close(release)
	run := receive(t, done)
	if run.err != nil || run.outcome.Result == nil || string(run.outcome.Result.Value) != `"done"` {
		t.Fatalf("Run() = %+v, %v", run.outcome, run.err)
	}
}

func TestProgramSuspendIdempotentPredicateFalse(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	wait := IdempotentFunction{
		Idempotent: func(json.RawMessage) bool { return false },
		Invoke: func(ctx context.Context, _ Call, _ json.RawMessage) (json.RawMessage, error) {
			close(entered)
			select {
			case <-release:
				return json.RawMessage(`1`), nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		},
	}
	r := newRuntime(t, Config{})
	p := r.Program("return await wait()", ProgramOptions{})
	done := make(chan outcomeResult, 1)
	go func() {
		outcome, err := p.Run(t.Context(), RunOptions{Globals: Globals{"wait": wait}})
		done <- outcomeResult{outcome, err}
	}()
	receive(t, entered)
	_, err := p.Suspend(t.Context(), SuspendOptions{})
	if _, ok := errors.AsType[*SuspendError](err); !ok {
		t.Fatalf("Suspend() error = %v, want *SuspendError", err)
	}
	close(release)
	if result := receive(t, done); result.err != nil || result.outcome.Result == nil || string(result.outcome.Result.Value) != "1" {
		t.Fatalf("Run() = %+v, %v", result.outcome, result.err)
	}
}

func TestProgramSuspendTooLarge(t *testing.T) {
	r := newRuntime(t, Config{SourceBytes: 1 << 20})
	source := `const padding = "` + strings.Repeat("x", 400000) + `"; return await wait();`
	entered := make(chan struct{})
	release := make(chan struct{})
	wait := IdempotentFunction{
		Idempotent: func(json.RawMessage) bool { return true },
		Invoke: func(ctx context.Context, _ Call, _ json.RawMessage) (json.RawMessage, error) {
			close(entered)
			select {
			case <-release:
				return json.RawMessage("42"), nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		},
	}
	p := r.Program(source, ProgramOptions{})
	done := make(chan outcomeResult, 1)
	go func() {
		outcome, err := p.Run(t.Context(), RunOptions{Globals: Globals{"wait": wait}})
		done <- outcomeResult{outcome, err}
	}()
	receive(t, entered)
	if _, err := p.Suspend(t.Context(), SuspendOptions{}); err == nil {
		t.Fatal("Suspend accepted oversized snapshot")
	} else if suspendErr, ok := errors.AsType[*SuspendError](err); !ok || len(suspendErr.Running) != 0 {
		t.Fatalf("Suspend oversized error = %#v", err)
	}
	close(release)
	result := receive(t, done)
	if result.err != nil || result.outcome.Result == nil || string(result.outcome.Result.Value) != "42" {
		t.Fatalf("Run after refused suspend = %+v, %v", result.outcome, result.err)
	}
}

func TestProgramDurableResume(t *testing.T) {
	var mu sync.Mutex
	var starts, waits, cancels int
	var startKey, waitKey string
	var waitState, waitArgs json.RawMessage
	waitEntered := make(chan struct{})
	approve := DurableFunction{
		Start: func(_ context.Context, call Call, args json.RawMessage) (json.RawMessage, error) {
			mu.Lock()
			starts++
			startKey = call.Key
			mu.Unlock()
			return json.RawMessage(`{"job":7}`), nil
		},
		Wait: func(ctx context.Context, call DurableCall, state json.RawMessage) (json.RawMessage, error) {
			mu.Lock()
			waits++
			n := waits
			waitKey = call.Key
			waitState = append(json.RawMessage(nil), state...)
			waitArgs = append(json.RawMessage(nil), call.Args...)
			mu.Unlock()
			if n == 1 {
				close(waitEntered)
				<-ctx.Done()
				return nil, ctx.Err()
			}
			return json.RawMessage(`"approved"`), nil
		},
		Cancel: func(context.Context, DurableCall, json.RawMessage) error {
			mu.Lock()
			cancels++
			mu.Unlock()
			return nil
		},
	}
	globals := Globals{"approve": approve}

	r := newRuntime(t, Config{})
	p := r.Program(`return await approve("deploy")`, ProgramOptions{})
	done := make(chan outcomeResult, 1)
	go func() {
		outcome, err := p.Run(t.Context(), RunOptions{Globals: globals})
		done <- outcomeResult{outcome, err}
	}()
	receive(t, waitEntered)
	suspended, err := p.Suspend(t.Context(), SuspendOptions{})
	if err != nil {
		t.Fatalf("Suspend() error = %v", err)
	}
	if suspended.Suspended == nil {
		t.Fatalf("unexpected outcome: %+v", suspended)
	}
	run := receive(t, done)
	if run.err != nil || run.outcome.Suspended == nil {
		t.Fatalf("Run after suspend = %+v, %v", run.outcome, run.err)
	}

	wrong := newRuntime(t, Config{})
	if _, err := wrong.Resume(suspended.Suspended.State).Run(t.Context(), RunOptions{Globals: Globals{"other": echo}}); err == nil {
		t.Fatal("resumed with mismatched globals")
	} else if _, ok := errors.AsType[*SnapshotError](err); !ok {
		t.Fatalf("mismatched globals error = %v, want *SnapshotError", err)
	}

	other := newRuntime(t, Config{})
	resumed := other.Resume(suspended.Suspended.State)
	result, err := resumed.Run(t.Context(), RunOptions{Globals: globals})
	if err != nil {
		t.Fatalf("resumed Run() error = %v", err)
	}
	if result.Result == nil || string(result.Result.Value) != `"approved"` {
		t.Fatalf("resumed outcome = %+v", result)
	}
	mu.Lock()
	defer mu.Unlock()
	if starts != 1 || waits != 2 || startKey == "" || startKey != waitKey {
		t.Fatalf("starts=%d waits=%d startKey=%q waitKey=%q", starts, waits, startKey, waitKey)
	}
	if string(waitState) != `{"job":7}` || string(waitArgs) != `"deploy"` {
		t.Fatalf("wait state=%s args=%s", waitState, waitArgs)
	}
	if cancels != 0 {
		t.Fatalf("cancels = %d, want 0", cancels)
	}
}

func TestProgramResumeErrors(t *testing.T) {
	r := newRuntime(t, Config{})
	if _, err := r.Resume(nil).Run(t.Context(), RunOptions{}); err == nil {
		t.Fatal("empty snapshot resumed")
	} else if _, ok := errors.AsType[*SnapshotError](err); !ok {
		t.Fatalf("empty snapshot error = %v", err)
	}
	if _, err := r.Resume(Snapshot("not json")).Run(t.Context(), RunOptions{}); err == nil {
		t.Fatal("corrupt snapshot resumed")
	} else if _, ok := errors.AsType[*SnapshotError](err); !ok {
		t.Fatalf("corrupt snapshot error = %v", err)
	}
}

func TestScriptProgram(t *testing.T) {
	r := newRuntime(t, Config{})
	script := mustCompile(t, r, `return await echoKey(21)`)
	var key string
	p := script.Program(ProgramOptions{RunID: "script-run"})
	outcome, err := p.Run(t.Context(), RunOptions{Globals: Globals{"echoKey": func(_ context.Context, call Call, arg json.RawMessage) (json.RawMessage, error) {
		key = call.Key
		return arg, nil
	}}})
	if err != nil || outcome.Result == nil || string(outcome.Result.Value) != "21" {
		t.Fatalf("Script.Program outcome = %+v, %v", outcome, err)
	}
	if !strings.HasPrefix(key, "script-run:") {
		t.Fatalf("call key = %q", key)
	}
}

func TestScriptProgramSuspend(t *testing.T) {
	r := newRuntime(t, Config{Timeout: 10 * time.Second})
	script := mustCompile(t, r, "while (true) {}")
	p := script.Program(ProgramOptions{})
	done := make(chan outcomeResult, 1)
	go func() {
		outcome, err := p.Run(t.Context(), RunOptions{})
		done <- outcomeResult{outcome, err}
	}()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	outcome, err := p.Suspend(ctx, SuspendOptions{})
	if err != nil || outcome.Suspended == nil || len(outcome.Suspended.State) == 0 {
		t.Fatalf("compiled script suspend = %+v, %v", outcome, err)
	}
	run := receive(t, done)
	if run.err != nil || run.outcome.Suspended == nil {
		t.Fatalf("compiled script run = %+v, %v", run.outcome, run.err)
	}
}

func TestProgramBindingsAndTypeScript(t *testing.T) {
	r := newRuntime(t, Config{})
	p := r.Program(`return answer + 1`, ProgramOptions{
		Bindings: map[string]json.RawMessage{"answer": json.RawMessage("41")},
	})
	outcome, err := p.Run(t.Context(), RunOptions{})
	if err != nil || outcome.Result == nil || string(outcome.Result.Value) != "42" {
		t.Fatalf("bindings outcome = %+v, %v", outcome, err)
	}
	programOpts := ProgramOptions{TypeScript: true}
	executeOpts := ExecuteOptions{ProgramOptions: programOpts}
	result, err := r.Execute(t.Context(), `const answer: number = 41; return answer + 1`, executeOpts)
	if err != nil || string(result.Value) != "42" {
		t.Fatalf("typescript result = %+v, %v", result, err)
	}

	// A type-only default export must be erased, not treated as a runtime module export.
	script, err := r.Compile(t.Context(), `
		export default interface Input { answer: number }
		const input: Input = { answer: 41 }
		return input.answer + 1
	`, CompileOptions{TypeScript: true})
	if err != nil {
		t.Fatal(err)
	}
	result, err = script.Execute(t.Context(), ExecuteOptions{})
	if err != nil || string(result.Value) != "42" {
		t.Fatalf("compiled typescript result = %+v, %v", result, err)
	}
	boundScript, err := r.Compile(t.Context(), `return answer + 1`, CompileOptions{})
	if err != nil {
		t.Fatal(err)
	}
	boundOpts := ProgramOptions{
		Bindings: map[string]json.RawMessage{"answer": json.RawMessage("41")},
	}
	outcome, err = boundScript.Program(boundOpts).Run(t.Context(), RunOptions{})
	if err != nil || outcome.Result == nil || string(outcome.Result.Value) != "42" {
		t.Fatalf("compiled bindings outcome = %+v, %v", outcome, err)
	}
	executeOpts = ExecuteOptions{ProgramOptions: boundOpts}
	result, err = boundScript.Execute(t.Context(), executeOpts)
	if err != nil || string(result.Value) != "42" {
		t.Fatalf("compiled execute bindings result = %+v, %v", result, err)
	}
	_, err = r.Program(`return answer`, ProgramOptions{
		Bindings: map[string]json.RawMessage{"answer": json.RawMessage("not json")},
	}).Run(t.Context(), RunOptions{})
	expectKind(t, err, Compile)
}

func TestHostErrorKind(t *testing.T) {
	r := newRuntime(t, Config{})
	var calls atomic.Int32
	globals := Globals{"fail": func(context.Context, Call, json.RawMessage) (json.RawMessage, error) {
		calls.Add(1)
		return nil, HostError{Kind: "Denied", Message: "nope", Suggestions: []string{"try read"}}
	}}
	_, err := r.Execute(t.Context(), `return await fail()`, execOpts(globals))
	e, ok := errors.AsType[*Error](err)
	if !ok || e.Code != "Denied" || !strings.Contains(err.Error(), "nope") || calls.Load() != 1 {
		t.Fatalf("HostError diagnostic = %#v, %v", e, err)
	}
}
