package psychoscript

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

func newRuntime(t testing.TB, cfg Config) *Runtime {
	t.Helper()
	if cfg.CompilationCacheDir == "" {
		cfg.CompilationCacheDir = testCompilationCacheDir
	}
	r, err := New(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := r.Close(context.Background()); err != nil {
			t.Error(err)
		}
	})
	return r
}

func echo(_ context.Context, _ Call, arg json.RawMessage) (json.RawMessage, error) {
	return arg, nil
}

func execOpts(globals Globals) ExecuteOptions {
	if globals == nil {
		return ExecuteOptions{}
	}
	runOpts := RunOptions{Globals: globals}
	return ExecuteOptions{RunOptions: runOpts}
}

func expectKind(t *testing.T, err error, want Kind) {
	t.Helper()
	if e, ok := errors.AsType[*Error](err); !ok || e.Kind != want {
		t.Fatalf("want %s, got %v", want, err)
	}
}

func expect(t *testing.T, r *Runtime, source string, functions Globals, want string) Result {
	t.Helper()
	result, err := r.Execute(t.Context(), source, execOpts(functions))
	if err != nil || string(result.Value) != want {
		t.Fatalf("%s: want %s, got %.100s: %v", source, want, result.Value, err)
	}
	return result
}

func receive[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case value := <-ch:
		return value
	case <-time.After(10 * time.Second):
		t.Fatal("channel deadline exceeded")
		panic("unreachable")
	}
}

func TestInvalidConfig(t *testing.T) {
	for _, cfg := range []Config{
		{CompileWorkers: -1}, {CompileWorkers: 17},
		{Timeout: -1}, {MemoryPages: 65537}, {Depth: 65}, {MaxParallel: -1},
		{MaxConcurrent: -1}, {SourceBytes: 2 << 20}, {HostBytes: -1},
	} {
		_, err := New(t.Context(), cfg)
		expectKind(t, err, Budget)
	}
}

// Share compilation across cases, not JavaScript state.
func TestExecute(t *testing.T) {
	r := newRuntime(t, Config{})
	functions := Globals{"echo": echo}
	for _, tc := range []struct{ name, source, want string }{
		{"arithmetic", "return 6*7", "42"},
		{"prefix depth", "return " + strings.Repeat("!", 500) + "0", "false"},
		{"recursive JS", "function sum(n){return n ? n+sum(n-1) : 0} return sum(1000)", "500500"},
		{"large source", "let n=0;" + strings.Repeat("n += 1;\n", 8188) + "return n", "8188"},
		{"clock and random", "return Date.now()>0 && Math.random()>=0 && crypto.randomUUID().length===36", "true"},
		{"await", "return await echo(21) * 2", "42"},
		{"chained", "return await echo(await echo({b:1,a:2}))", `{"b":1,"a":2}`},
		{"object", "return await echo({n:NaN,b:undefined})", `{"n":null}`},
		{"undefined", "return undefined", "null"},
		{"null argument and result", "return await echo(null)", "null"},
		{"numbers", "return [NaN,Infinity,undefined,9007199254740993]", "[null,null,null,9007199254740992]"},
		{"no network or process", "return [typeof fetch,typeof process]", `["undefined","undefined"]`},
		{"no node modules", "try{require('node:fs');return true}catch(e){return false}", "false"},
		{"locale fallback", "return 1.5.toLocaleString('de')", `"1.5"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			expect(t, r, tc.source, functions, tc.want)
		})
	}

	t.Run("isolation", func(t *testing.T) {
		expect(t, r, "echo.leak=3; Object.prototype.leak=4; return echo.leak", functions, "3")
		expect(t, r, "return [typeof echo.leak,typeof ({}).leak,typeof host]", functions, `["undefined","undefined","undefined"]`)
		expect(t, r, "return typeof echo", nil, `"undefined"`)
	})
	t.Run("namespaces", func(t *testing.T) {
		echo := func(_ context.Context, _ Call, arg json.RawMessage) (json.RawMessage, error) {
			return arg, nil
		}
		globals := Globals{
			"tools": Namespace{
				"echo": echo,
				"deep": Namespace{"read": echo},
			},
		}
		expect(t, r, `return [await tools.echo(1), await tools.deep.read("x"), typeof tools.missing]`, globals, `[1,"x","undefined"]`)
	})
	t.Run("zero arguments", func(t *testing.T) {
		globals := Globals{"f": func(_ context.Context, _ Call, arg json.RawMessage) (json.RawMessage, error) {
			return arg, nil
		}}
		expect(t, r, "return await f()", globals, "null")
		expect(t, r, `try { await f(1, 2) } catch (e) { return e.message }`, globals, `"expected at most one JSON argument"`)
		expect(t, r, `try { await f(undefined) } catch (e) { return e.message }`, globals, `"invalid argument"`)
	})
	t.Run("fresh providers", func(t *testing.T) {
		const src = "return crypto.randomUUID()"
		one, err := r.Execute(t.Context(), src, execOpts(nil))
		if err != nil {
			t.Fatal(err)
		}
		two, err := r.Execute(t.Context(), src, execOpts(nil))
		if err != nil || string(one.Value) == string(two.Value) {
			t.Fatalf("repeated randomness or error: %v", err)
		}
	})
	t.Run("mailbox growth", func(t *testing.T) {
		// Grow the input for source, then for a much larger reply. A callback
		// may return the same Go bytes it received from the previous exchange.
		const src = `const s = 'x'.repeat(262144) + 'Ω';
            const a = await echo({s});
            const b = await echo(a.s.length);
            return [a.s === s, b]`
		expect(t, r, strings.Repeat(" ", 4096)+src, functions, "[true,262145]")
	})
	t.Run("escaped UTF-8 across chunks", func(t *testing.T) {
		const src = `return await echo(('x'.repeat(255)+'🦀\n"\\\u0000').repeat(128))`
		want, err := json.Marshal(strings.Repeat(strings.Repeat("x", 255)+"🦀\n\"\\\x00", 128))
		if err != nil {
			t.Fatal(err)
		}
		expect(t, r, src, functions, string(want))
	})
	t.Run("reply batch across frame limit", func(t *testing.T) {
		functions := Globals{"big": func(_ context.Context, _ Call, arg json.RawMessage) (json.RawMessage, error) {
			return json.Marshal(strings.Repeat(string(arg), 600000))
		}}
		expect(t, r, `const [a,b]=await Promise.all([big(1),big(2)]);return [a.length,b.length,a[0],b[0]]`, functions, `[600000,600000,"1","2"]`)
	})
	t.Run("logs and stats", func(t *testing.T) {
		result := expect(t, r, "console.log('hello'); return await echo(42)", functions, "42")
		if len(result.Logs) != 1 || result.Logs[0] != "hello" {
			t.Errorf("logs: %q", result.Logs)
		}
		stats := result.Stats
		if stats.Calls != 1 || stats.Exchanges < 2 || stats.HostBytes != 4 {
			t.Errorf("stats: %+v", stats)
		}
	})
	t.Run("diagnostics", func(t *testing.T) {
		_, err := r.Execute(t.Context(), "\nreturn )", execOpts(nil))
		e, ok := errors.AsType[*Error](err)
		if !ok || e.Kind != Compile || e.Line != 2 || e.Column == 0 || e.Code == "" {
			t.Fatalf("expected compile diagnostic at line 2, got %v", err)
		}
		for _, source := range []string{
			"throw new Error('test')",
			"return 1n",
			"let x={}; x.x=x; return x",
			"return unlisted(1)",
			"return await new Promise(()=>{})",
		} {
			_, err := r.Execute(t.Context(), source, execOpts(functions))
			expectKind(t, err, JavaScript)
		}
	})
	t.Run("host failures", func(t *testing.T) { testHostFailures(t, r) })
	t.Run("reverse", func(t *testing.T) { testReverse(t, r) })
	t.Run("loser cleanup", func(t *testing.T) { testLoserCleanup(t, r) })
	t.Run("saturated", func(t *testing.T) {
		const source = `return (await Promise.all(Array.from({length:32},(_,i)=>echo(i)))).length`
		result := expect(t, r, source, functions, "32")
		if result.Stats.Calls != 32 {
			t.Fatal(result.Stats)
		}
	})
	t.Run("parallel", func(t *testing.T) {
		var wg sync.WaitGroup
		for i := range 16 {
			wg.Go(func() {
				source := fmt.Sprintf("return await echo(%d)", i)
				result, err := r.Execute(t.Context(), source, execOpts(functions))
				if err != nil || string(result.Value) != fmt.Sprint(i) {
					t.Errorf("%d: %s %v", i, result.Value, err)
				}
			})
		}
		wg.Wait()
	})
	t.Run("cpu deadline", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
		defer cancel()
		result, err := r.Execute(ctx, "while(true){}", execOpts(nil))
		if !errors.Is(err, context.DeadlineExceeded) || result.Stats.Exchanges == 0 {
			t.Fatalf("%+v %v", result.Stats, err)
		}
		expect(t, r, "return 42", nil, "42")
	})
}

func testHostFailures(t *testing.T, r *Runtime) {
	for _, tc := range []struct {
		name string
		fn   Function
	}{
		{"error", func(context.Context, Call, json.RawMessage) (json.RawMessage, error) {
			return nil, errors.New("private")
		}},
		{"panic", func(context.Context, Call, json.RawMessage) (json.RawMessage, error) {
			panic("private")
		}},
		{"Goexit", func(context.Context, Call, json.RawMessage) (json.RawMessage, error) {
			runtime.Goexit()
			return nil, nil
		}},
		{"invalid JSON", func(context.Context, Call, json.RawMessage) (json.RawMessage, error) {
			return json.RawMessage("not json"), nil
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			functions := Globals{"f": tc.fn}
			expect(t, r, `try { await f(null) } catch(e) { return e.message }`, functions, `"host function failed"`)
			_, err := r.Execute(t.Context(), "return await f(null)", execOpts(functions))
			expectKind(t, err, HostFailure)
			if e, ok := errors.AsType[*Error](err); !ok || e.Code != "HostError" {
				t.Fatalf("expected HostError diagnostic, got %+v", e)
			}
			if strings.Contains(err.Error(), "private") {
				t.Fatal(err)
			}
		})
	}
	t.Run("visible HostError", func(t *testing.T) {
		for name, hostErr := range map[string]error{
			"value":   HostError{Message: "safe detail"},
			"pointer": &HostError{Message: "safe detail"},
			"wrapped": fmt.Errorf("outer: %w", HostError{Message: "safe detail"}),
		} {
			t.Run(name, func(t *testing.T) {
				functions := Globals{"f": func(context.Context, Call, json.RawMessage) (json.RawMessage, error) {
					return nil, hostErr
				}}
				expect(t, r, `try { await f() } catch(e) { return e.message }`, functions, `"safe detail"`)
				_, err := r.Execute(t.Context(), "return await f()", execOpts(functions))
				expectKind(t, err, HostFailure)
				if !strings.Contains(err.Error(), "safe detail") {
					t.Fatalf("unexpected error: %v", err)
				}
			})
		}
		t.Run("escaped message", func(t *testing.T) {
			message := "line 1\n\"quoted\" λ"
			functions := Globals{"f": func(context.Context, Call, json.RawMessage) (json.RawMessage, error) {
				return nil, HostError{Message: message}
			}}
			want, err := json.Marshal(message)
			if err != nil {
				t.Fatal(err)
			}
			expect(t, r, `try { await f() } catch(e) { return e.message }`, functions, string(want))
		})
	})
}

func TestLimits(t *testing.T) {
	r := newRuntime(t, Config{
		MemoryPages: 192,
		Steps:       10_000,
		HeapBytes:   2 << 20,
		SourceBytes: 1024,
		OutputBytes: 1024,
		LogBytes:    40,
		HostBytes:   10,
		MaxCalls:    3,
		MaxPending:  2,
	})
	for _, tc := range []struct{ name, source string }{
		{"steps", "while(true){}"},
		{"heap", "return new ArrayBuffer(16*1024*1024).byteLength"},
		{"output", "return 'x'.repeat(1024)"},
		{"source", strings.Repeat(" ", 1025)},
		{"total calls", "for(let i=0;i<4;i++) await f(1)"},
		{"pending calls", "return await Promise.all([f(1),f(2),f(3)])"},
		{"cumulative traffic", "await f(123); await f(123)"},
		{"uncatchable budget", "try { await f(123456) } catch(e) { return 1 }"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := r.Execute(t.Context(), tc.source, execOpts(Globals{"f": echo}))
			expectKind(t, err, Budget)
		})
	}
	t.Run("log truncation", func(t *testing.T) {
		result := expect(t, r, "console.log('b'.repeat(100)); return 3", nil, "3")
		if !result.Stats.LogsTruncated {
			t.Fatal(result)
		}
	})
	t.Run("trap recovery", func(t *testing.T) {
		// The transient must exceed the entire 192-page linear memory,
		// independently of how much space is reserved for the guest stack.
		_, err := r.Execute(t.Context(), "return 'a'.repeat(16*1024*1024).length", execOpts(nil))
		expectKind(t, err, Trap)
		expect(t, r, "return 42", nil, "42")
	})
}

func TestShutdown(t *testing.T) {
	r := newRuntime(t, Config{CompileWorkers: 2, MaxConcurrent: 1, MaxParallel: 1})
	done := make(chan error, 1)
	run := func(ctx context.Context, fn Function) {
		_, err := r.Execute(ctx, "return await f(1)", execOpts(Globals{"f": fn}))
		done <- err
	}

	t.Run("noncooperative handler retains its slot", func(t *testing.T) {
		started, release, stopped := make(chan struct{}), make(chan struct{}), make(chan struct{})
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go run(ctx, func(context.Context, Call, json.RawMessage) (json.RawMessage, error) {
			close(started)
			<-release
			close(stopped)
			return nil, nil
		})
		receive(t, started)
		cancel()
		if err := receive(t, done); !errors.Is(err, context.Canceled) {
			t.Error(err)
		}
		if len(r.hostSlots) != 1 {
			t.Error("late callback was uncharged")
		}
		close(release)
		receive(t, stopped)
	})

	entered, exited := make(chan struct{}), make(chan struct{})
	go run(t.Context(), func(ctx context.Context, _ Call, _ json.RawMessage) (json.RawMessage, error) {
		close(entered)
		<-ctx.Done()
		close(exited)
		return nil, ctx.Err()
	})
	receive(t, entered)

	// Race new admissions against shutdown while the sole instance is busy.
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			if err := r.Close(t.Context()); err != nil {
				t.Error(err)
			}
		})
		wg.Go(func() {
			_, err := r.Execute(t.Context(), "return 42", execOpts(nil))
			if !errors.Is(err, context.Canceled) && !errors.Is(err, ErrClosed) {
				t.Errorf("concurrent start: %v", err)
			}
		})
	}
	wg.Wait()
	receive(t, exited)
	if err := receive(t, done); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if _, err := r.Execute(t.Context(), "return 42", execOpts(nil)); !errors.Is(err, ErrClosed) {
		t.Fatal(err)
	}
}
