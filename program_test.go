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

func mustCompile(t *testing.T, r *Runtime, source string) *Program {
	t.Helper()
	p, err := r.Compile(t.Context(), source)
	if err != nil {
		t.Fatal(err)
	}
	if p.SizeBytes() <= 0 || uint64(p.SizeBytes()) > uint64(r.cfg.MemoryPages)<<16 {
		t.Fatalf("unexpected image size: %d", p.SizeBytes())
	}
	return p
}

func TestProgram(t *testing.T) {
	r := newRuntime(t, Config{CompileWorkers: 2})
	t.Run("parallel first compile", func(t *testing.T) {
		var wg sync.WaitGroup
		for n := range 8 {
			wg.Go(func() {
				p, err := r.Compile(t.Context(), fmt.Sprintf("return %d", n))
				if err != nil {
					t.Error(err)
					return
				}
				got, err := p.Execute(t.Context(), nil)
				if err != nil || string(got.Value) != fmt.Sprint(n) {
					t.Errorf("%d: %s %v", n, got.Value, err)
				}
			})
		}
		wg.Wait()
	})
	t.Run("compile does not execute", func(t *testing.T) {
		p := mustCompile(t, r, "throw new Error('only at execution')")
		_, err := p.Execute(t.Context(), nil)
		expectKind(t, err, JavaScript)
	})
	t.Run("diagnostics", func(t *testing.T) {
		const src = "\nreturn )"
		_, direct := r.Execute(t.Context(), src, nil)
		p, err := r.Compile(t.Context(), src)
		expectKind(t, err, Compile)
		d, _ := errors.AsType[*Error](direct)
		c, _ := errors.AsType[*Error](err)
		if p != nil || d == nil || *c != *d || c.Line != 2 || c.Column == 0 {
			t.Fatalf("direct: %v, compiled: %v", d, c)
		}
		_, err = r.Compile(t.Context(), "\xff")
		expectKind(t, err, Compile)
		_, err = r.Compile(t.Context(), strings.Repeat("x", r.cfg.SourceBytes+1))
		expectKind(t, err, Budget)
	})
	t.Run("fresh capabilities and VM", func(t *testing.T) {
		p := mustCompile(t, r, `
            if (Object.prototype.leak || host.leak) throw new Error("state leaked");
            Object.prototype.leak=1; host.leak=1;
            console.log("one");
            if (typeof host.f !== "function") return "absent";
            return await Promise.all([host.f(1),host.f(2)])
        `)
		var wg sync.WaitGroup
		for n := range 16 {
			wg.Go(func() {
				var functions Functions
				want, calls := `"absent"`, 0
				if n%2 == 0 {
					functions = Functions{"f": func(_ context.Context, arg json.RawMessage) (json.RawMessage, error) {
						return fmt.Appendf(nil, "%d%s", n+1, arg), nil
					}}
					want, calls = fmt.Sprintf("[%d1,%d2]", n+1, n+1), 2
				}
				result, err := p.Execute(t.Context(), functions)
				if err != nil || string(result.Value) != want || result.Stats.Calls != calls || len(result.Logs) != 1 || result.Logs[0] != "one" {
					t.Errorf("want %s, got %s %+v, %v", want, result.Value, result.Stats, err)
				}
			})
		}
		wg.Wait()
		_, err := p.Execute(t.Context(), Functions{"bad name": echo})
		expectKind(t, err, HostFailure)
	})
	t.Run("fresh randomness", func(t *testing.T) {
		p := mustCompile(t, r, "return crypto.randomUUID()")
		a, err := p.Execute(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		b, err := p.Execute(t.Context(), nil)
		if err != nil || string(a.Value) == string(b.Value) {
			t.Fatalf("reused randomness: %s %s %v", a.Value, b.Value, err)
		}
	})
	t.Run("large source and reply", func(t *testing.T) {
		source := "let n=0;" + strings.Repeat("n += 1;\n", 4096) + `return [n,(await host.echo("λ".repeat(131072))).length]`
		p := mustCompile(t, r, source)
		for range 2 {
			got, err := p.Execute(t.Context(), Functions{"echo": echo})
			if err != nil || string(got.Value) != "[4096,131072]" {
				t.Fatalf("got %s: %v", got.Value, err)
			}
		}
	})
	t.Run("cancellation", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if _, err := r.Compile(ctx, "return 1"); !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
		p := mustCompile(t, r, "if (host.busy) while(true){}; return 42")
		deadline, stop := context.WithTimeout(t.Context(), 30*time.Millisecond)
		defer stop()
		if _, err := p.Execute(deadline, Functions{"busy": echo}); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatal(err)
		}
		if got, err := p.Execute(t.Context(), nil); err != nil || string(got.Value) != "42" {
			t.Fatalf("after cancellation: %s %v", got.Value, err)
		}
	})
}

func TestProgramLimits(t *testing.T) {
	r := newRuntime(t, Config{
		CompileWorkers: 2, MemoryPages: 192, Steps: 10000, HeapBytes: 2 << 20,
		SourceBytes: 1 << 20, OutputBytes: 1024, HostBytes: 4, MaxCalls: 1,
	})
	// Even source within the configured limit can overflow its JSON envelope.
	_, err := r.Compile(t.Context(), strings.Repeat("\n", 1<<19))
	expectKind(t, err, Budget)
	for _, src := range []string{
		"while(true){}",
		"return new ArrayBuffer(16*1024*1024).byteLength",
		"return 'x'.repeat(2048)",
		"return await host.f(123)",
		"await host.f(1);return await host.f(2)",
	} {
		p := mustCompile(t, r, src)
		for range 2 {
			_, err := p.Execute(t.Context(), Functions{"f": echo})
			expectKind(t, err, Budget)
		}
	}
	p := mustCompile(t, r, "return host.f ? 'x'.repeat(16*1024*1024).length : 42")
	_, err = p.Execute(t.Context(), Functions{"f": echo})
	expectKind(t, err, Trap)
	if got, err := p.Execute(t.Context(), nil); err != nil || string(got.Value) != "42" {
		t.Fatalf("after trap: %s %v", got.Value, err)
	}
}

func TestProgramShutdown(t *testing.T) {
	r := newRuntime(t, Config{CompileWorkers: 2, MaxConcurrent: 1})
	p := mustCompile(t, r, "return await host.hold(null)")
	entered := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		_, err := p.Execute(t.Context(), Functions{"hold": func(ctx context.Context, _ json.RawMessage) (json.RawMessage, error) {
			close(entered)
			<-ctx.Done()
			return nil, ctx.Err()
		}})
		done <- err
	}()
	receive(t, entered)
	// Compilation may not bypass the execution cap.
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
	defer cancel()
	if _, err := r.Compile(ctx, "return 1"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("queued compile: %v", err)
	}
	if err := r.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := receive(t, done); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if _, err := p.Execute(t.Context(), nil); !errors.Is(err, ErrClosed) {
		t.Fatal(err)
	}
	if _, err := r.Compile(t.Context(), "return 1"); !errors.Is(err, ErrClosed) {
		t.Fatal(err)
	}
}
