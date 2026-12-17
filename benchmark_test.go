package psychoscript

import (
	"bytes"
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func BenchmarkCompile(b *testing.B) {
	benchmarkCompile(b, Config{})
}

func BenchmarkCompileParallel(b *testing.B) {
	benchmarkCompile(b, Config{CompileWorkers: 4})
}

// Seed the disk cache outside the timed loop. Close the seed runtime
// first so every iteration creates a new, independent compiler engine.
func BenchmarkCompileCached(b *testing.B) {
	cfg := Config{CompilationCacheDir: b.TempDir()}
	r, err := New(b.Context(), cfg)
	if err != nil {
		b.Fatal(err)
	}
	if err := r.Close(b.Context()); err != nil {
		b.Fatal(err)
	}
	benchmarkCompile(b, cfg)
}

func benchmarkCompile(b *testing.B, cfg Config) {
	b.ReportAllocs()
	for b.Loop() {
		r, err := New(b.Context(), cfg)
		if err != nil {
			b.Fatal(err)
		}
		if err := r.Close(b.Context()); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkExecute(b *testing.B) {
	r := newRuntime(b, Config{MaxCalls: 128, MaxPending: 128, Steps: 10_000_000})
	functions := Globals{"echo": echo}
	for _, tc := range []struct{ name, source string }{
		{"Arithmetic", "return 6 * 7"},
		{"Callback", "return await echo(42)"},
		{"Sequential100", "let v = 0; for (let i = 0; i < 100; i++) v = await echo(v + 1); return v"},
		{"Fanout32", "return await Promise.all(Array.from({length:32},(_,i)=>echo(i)))"},
		{"JSON256KiB", "return await echo({data:'x'.repeat(262144)})"},
	} {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				result, err := r.Execute(b.Context(), tc.source, execOpts(functions))
				if err != nil {
					b.Fatal(err)
				}
				if len(result.Value) == 0 {
					b.Fatal("missing result")
				}
			}
		})
	}
	// Each run includes parsing, compilation and execution. Check the answer
	// so a broken optimizer cannot win by skipping part of the workload.
	for _, tc := range []struct{ name, source, want string }{
		{"Compute", "let v=0; for(let i=0;i<10000;i++) v+=i; return v", "49995000"},
		{"Source32KiB", "let n=0;" + strings.Repeat("n += 1;\n", 4096) + "return n", "4096"},
		{"Regex", `return "ab123 cd456 ".repeat(512).match(/[a-z]+\d+/g).length`, "1024"},
		{"Objects", `const rows=Array.from({length:512},(_,n)=>({id:n,value:n*3}));
            return rows.filter(x=>x.id%2===0).reduce((s,x)=>s+x.value,0)`, "195840"},
	} {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				result, err := r.Execute(b.Context(), tc.source, execOpts(nil))
				if err != nil || string(result.Value) != tc.want {
					b.Fatalf("want %s, got %s: %v", tc.want, result.Value, err)
				}
			}
		})
	}

	b.Run("Concurrent", func(b *testing.B) {
		b.ReportAllocs()
		b.RunParallel(func(pb *testing.PB) {
			for pb.Next() {
				result, err := r.Execute(b.Context(), "return 6 * 7", execOpts(functions))
				if err != nil || string(result.Value) != "42" {
					b.Errorf("unexpected result: %s, %v", result.Value, err)
					return
				}
			}
		})
	})

	// Unlike RunParallel's ns/op, latency includes the time each individual
	// request spends waiting for an execution slot.
	b.Run("Latency", func(b *testing.B) {
		const source = `const x = await echo({items:[1,2,3]}); return x.items.reduce((a,b)=>a+b,0)`
		var mu sync.Mutex
		samples := make([]time.Duration, 0, b.N)
		b.RunParallel(func(pb *testing.PB) {
			var local []time.Duration
			for pb.Next() {
				start := time.Now()
				result, err := r.Execute(b.Context(), source, execOpts(functions))
				local = append(local, time.Since(start))
				if err != nil || string(result.Value) != "6" {
					b.Errorf("unexpected result: %s, %v", result.Value, err)
					return
				}
			}
			mu.Lock()
			samples = append(samples, local...)
			mu.Unlock()
		})
		b.StopTimer()
		reportLatency(b, samples)
	})
}

func reportLatency(b *testing.B, samples []time.Duration) {
	slices.Sort(samples)
	for _, p := range []struct {
		rank int
		unit string
	}{{50, "p50-us"}, {95, "p95-us"}, {99, "p99-us"}} {
		if len(samples) > 0 {
			b.ReportMetric(float64(samples[(len(samples)*p.rank-1)/100])/float64(time.Microsecond), p.unit)
		}
	}
}

// Keep GOMAXPROCS and the host callback limit fixed while varying the
// number of closed-loop callers. Report wall time per request separately
// from the aggregate ns/op, which measures inverse throughput.
func BenchmarkScaling(b *testing.B) {
	r := newRuntime(b, Config{MaxConcurrent: 12})
	f := Globals{"echo": echo}
	for _, tc := range []struct{ name, source string }{
		{"Arithmetic", "return 6*7"},
		{"Callbacks", `const a=await Promise.all([echo(12),echo(13),echo(17)]);
            return await echo(a[0]+a[1]+a[2])`},
	} {
		p, err := r.Compile(b.Context(), tc.source, CompileOptions{})
		if err != nil {
			b.Fatal(err)
		}
		for _, workers := range []int{1, 2, 4, 8, 12} {
			b.Run(tc.name+"/"+strconv.Itoa(workers), func(b *testing.B) {
				b.ReportAllocs()
				samples := make([]time.Duration, b.N)
				var wg sync.WaitGroup
				b.ResetTimer()
				for i := range workers {
					wg.Go(func() {
						for j := i; j < b.N; j += workers {
							start := time.Now()
							res, err := p.Execute(b.Context(), execOpts(f))
							samples[j] = time.Since(start)
							if err != nil || string(res.Value) != "42" {
								b.Errorf("got %s, %v", res.Value, err)
								return
							}
						}
					})
				}
				wg.Wait()
				b.StopTimer()
				reportLatency(b, samples)
			})
		}
	}
}

// Compare similarly sized JSON strings with different escaping and UTF-8
// costs, plus a smaller payload with many separate numbers.
func BenchmarkPayload(b *testing.B) {
	r := newRuntime(b, Config{})
	f := Globals{"echo": echo}
	nums := make([]int, 8192)
	for i := range nums {
		nums[i] = i
	}
	for _, tc := range []struct {
		name, expr string
		want       any
	}{
		{"ASCII", "'x'.repeat(262144)", strings.Repeat("x", 262144)},
		{"Unicode", "'電'.repeat(87381)", strings.Repeat("電", 87381)},
		{"Dense", `'x\n'.repeat(87381)`, strings.Repeat("x\n", 87381)},
		{"Sparse", `('x'.repeat(1023)+'\n').repeat(255)`, strings.Repeat(strings.Repeat("x", 1023)+"\n", 255)},
		{"Numbers", "Array.from({length:8192},(_,i)=>i)", nums},
	} {
		b.Run(tc.name, func(b *testing.B) {
			want, err := json.Marshal(tc.want)
			if err != nil {
				b.Fatal(err)
			}
			source := "return await echo(" + tc.expr + ")"
			b.ReportAllocs()
			for b.Loop() {
				got, err := r.Execute(b.Context(), source, execOpts(f))
				if err != nil || !bytes.Equal(got.Value, want) {
					b.Fatalf("wrong result (length %d): %v", len(got.Value), err)
				}
			}
		})
	}
}
