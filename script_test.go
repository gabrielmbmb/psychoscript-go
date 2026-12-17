package psychoscript

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

func mustCompile(t *testing.T, r *Runtime, source string) *Script {
	t.Helper()
	p, err := r.Compile(t.Context(), source, CompileOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if p.SizeBytes() <= 0 || uint64(p.SizeBytes()) > uint64(r.cfg.MemoryPages)<<16 {
		t.Fatalf("unexpected image size: %d", p.SizeBytes())
	}
	return p
}

func TestScript(t *testing.T) {
	r := newRuntime(t, Config{CompileWorkers: 2})
	t.Run("parallel first compile", func(t *testing.T) {
		var wg sync.WaitGroup
		for n := range 8 {
			wg.Go(func() {
				p, err := r.Compile(t.Context(), fmt.Sprintf("return %d", n), CompileOptions{})
				if err != nil {
					t.Error(err)
					return
				}
				got, err := p.Execute(t.Context(), execOpts(nil))
				if err != nil || string(got.Value) != fmt.Sprint(n) {
					t.Errorf("%d: %s %v", n, got.Value, err)
				}
			})
		}
		wg.Wait()
	})
	t.Run("compile does not execute", func(t *testing.T) {
		p := mustCompile(t, r, "throw new Error('only at execution')")
		_, err := p.Execute(t.Context(), execOpts(nil))
		expectKind(t, err, JavaScript)
	})
	t.Run("diagnostics", func(t *testing.T) {
		const src = "\nreturn )"
		_, direct := r.Execute(t.Context(), src, execOpts(nil))
		p, err := r.Compile(t.Context(), src, CompileOptions{})
		expectKind(t, err, Compile)
		d, _ := errors.AsType[*Error](direct)
		c, _ := errors.AsType[*Error](err)
		if p != nil || d == nil || *c != *d || c.Line != 2 || c.Column == 0 {
			t.Fatalf("direct: %v, compiled: %v", d, c)
		}
		_, err = r.Compile(t.Context(), "\xff", CompileOptions{})
		expectKind(t, err, Compile)
		_, err = r.Compile(t.Context(), strings.Repeat("x", r.cfg.SourceBytes+1), CompileOptions{})
		expectKind(t, err, Budget)
	})
	t.Run("fresh capabilities and VM", func(t *testing.T) {
		p := mustCompile(t, r, `
            if (Object.prototype.leak) throw new Error("state leaked");
            Object.prototype.leak=1;
            console.log("one");
            if (typeof f !== "function") return "absent";
            return await Promise.all([f(1),f(2)])
        `)
		var wg sync.WaitGroup
		for n := range 16 {
			wg.Go(func() {
				var functions Globals
				want, calls := `"absent"`, 0
				if n%2 == 0 {
					functions = Globals{"f": func(_ context.Context, _ Call, arg json.RawMessage) (json.RawMessage, error) {
						return fmt.Appendf(nil, "%d%s", n+1, arg), nil
					}}
					want, calls = fmt.Sprintf("[%d1,%d2]", n+1, n+1), 2
				}
				result, err := p.Execute(t.Context(), execOpts(functions))
				if err != nil || string(result.Value) != want || result.Stats.Calls != calls || len(result.Logs) != 1 || result.Logs[0] != "one" {
					t.Errorf("want %s, got %s %+v, %v", want, result.Value, result.Stats, err)
				}
			})
		}
		wg.Wait()
		_, err := p.Execute(t.Context(), execOpts(Globals{"bad name": echo}))
		expectKind(t, err, HostFailure)
	})
	t.Run("fresh randomness", func(t *testing.T) {
		p := mustCompile(t, r, "return crypto.randomUUID()")
		a, err := p.Execute(t.Context(), execOpts(nil))
		if err != nil {
			t.Fatal(err)
		}
		b, err := p.Execute(t.Context(), execOpts(nil))
		if err != nil || string(a.Value) == string(b.Value) {
			t.Fatalf("reused randomness: %s %s %v", a.Value, b.Value, err)
		}
	})
	t.Run("large source and reply", func(t *testing.T) {
		source := "let n=0;" + strings.Repeat("n += 1;\n", 4096) + `return [n,(await echo("λ".repeat(131072))).length]`
		p := mustCompile(t, r, source)
		for range 2 {
			got, err := p.Execute(t.Context(), execOpts(Globals{"echo": echo}))
			if err != nil || string(got.Value) != "[4096,131072]" {
				t.Fatalf("got %s: %v", got.Value, err)
			}
		}
	})
	t.Run("cancellation", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if _, err := r.Compile(ctx, "return 1", CompileOptions{}); !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
		p := mustCompile(t, r, "if (typeof busy === \"function\") while(true){}; return 42")
		deadline, stop := context.WithTimeout(t.Context(), 30*time.Millisecond)
		defer stop()
		if _, err := p.Execute(deadline, execOpts(Globals{"busy": echo})); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatal(err)
		}
		if got, err := p.Execute(t.Context(), execOpts(nil)); err != nil || string(got.Value) != "42" {
			t.Fatalf("after cancellation: %s %v", got.Value, err)
		}
	})
}

func TestScriptLimits(t *testing.T) {
	r := newRuntime(t, Config{
		CompileWorkers: 2, MemoryPages: 192, Steps: 10000, HeapBytes: 2 << 20,
		SourceBytes: 1 << 20, OutputBytes: 1024, HostBytes: 4, MaxCalls: 1,
	})
	// Even source within the configured limit can overflow its JSON envelope.
	_, err := r.Compile(t.Context(), strings.Repeat("\n", 1<<19), CompileOptions{})
	expectKind(t, err, Budget)
	for _, src := range []string{
		"while(true){}",
		"return new ArrayBuffer(16*1024*1024).byteLength",
		"return 'x'.repeat(2048)",
		"return await f(123)",
		"await f(1);return await f(2)",
	} {
		p := mustCompile(t, r, src)
		for range 2 {
			_, err := p.Execute(t.Context(), execOpts(Globals{"f": echo}))
			expectKind(t, err, Budget)
		}
	}
	p := mustCompile(t, r, "return typeof f === \"function\" ? 'x'.repeat(16*1024*1024).length : 42")
	_, err = p.Execute(t.Context(), execOpts(Globals{"f": echo}))
	expectKind(t, err, Trap)
	if got, err := p.Execute(t.Context(), execOpts(nil)); err != nil || string(got.Value) != "42" {
		t.Fatalf("after trap: %s %v", got.Value, err)
	}
}

func TestScriptShutdown(t *testing.T) {
	r := newRuntime(t, Config{CompileWorkers: 2, MaxConcurrent: 1})
	p := mustCompile(t, r, "return await hold(null)")
	entered := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		_, err := p.Execute(t.Context(), execOpts(Globals{"hold": func(ctx context.Context, _ Call, _ json.RawMessage) (json.RawMessage, error) {
			close(entered)
			<-ctx.Done()
			return nil, ctx.Err()
		}}))
		done <- err
	}()
	receive(t, entered)
	// Compilation may not bypass the execution cap.
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
	defer cancel()
	if _, err := r.Compile(ctx, "return 1", CompileOptions{}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("queued compile: %v", err)
	}
	if err := r.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := receive(t, done); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if _, err := p.Execute(t.Context(), execOpts(nil)); !errors.Is(err, ErrClosed) {
		t.Fatal(err)
	}
	if _, err := r.Compile(t.Context(), "return 1", CompileOptions{}); !errors.Is(err, ErrClosed) {
		t.Fatal(err)
	}
}
