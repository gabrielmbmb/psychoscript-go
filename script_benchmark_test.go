package psychoscript

import (
	"strings"
	"testing"
)

// Use identical programs and callback registrations on both execution paths.
// Report preparation separately; no JS runs during Compile.
func BenchmarkScript(b *testing.B) {
	r := newRuntime(b, Config{Steps: 10_000_000})
	functions := Globals{"echo": echo}
	for _, tc := range []struct{ name, source, want string }{
		{"Arithmetic", "return 6 * 7", "42"},
		{"Callback", "return await echo(42)", "42"},
		{"Source2KiB", "let n=0;" + strings.Repeat("n += 1;\n", 256) + "return n", "256"},
		{"Source32KiB", "let n=0;" + strings.Repeat("n += 1;\n", 4096) + "return n", "4096"},
	} {
		b.Run(tc.name, func(b *testing.B) {
			p, err := r.Compile(b.Context(), tc.source, CompileOptions{})
			if err != nil {
				b.Fatal(err)
			}
			b.Run("Compile", func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					if _, err := r.Compile(b.Context(), tc.source, CompileOptions{}); err != nil {
						b.Fatal(err)
					}
				}
				b.ReportMetric(float64(p.SizeBytes()), "image-B")
			})
			for _, mode := range []string{"Direct", "Prepared"} {
				b.Run(mode, func(b *testing.B) {
					b.ReportAllocs()
					for b.Loop() {
						var result Result
						var err error
						if mode == "Direct" {
							result, err = r.Execute(b.Context(), tc.source, execOpts(functions))
						} else {
							result, err = p.Execute(b.Context(), execOpts(functions))
						}
						if err != nil || string(result.Value) != tc.want {
							b.Fatalf("want %s, got %s: %v", tc.want, result.Value, err)
						}
					}
				})
			}
		})
	}
}
