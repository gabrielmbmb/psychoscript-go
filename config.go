package psychoscript

import (
	"cmp"
	"time"

	"github.com/gabrielmbmb/psychoscript-go/internal/wasm"
)

// Config controls initialization and hard limits for a [Runtime]. Zero fields
// use defaults. Limits apply per execution unless marked as shared. Compile also
// uses Timeout, MemoryPages, SourceBytes and the shared MaxConcurrent cap.
type Config struct {
	Timeout time.Duration // Wall time including admission and host calls (5s).

	// CompilationCacheDir enables persistent caching of the embedded WASM's
	// native code. Empty disables disk caching. Use a dedicated, trusted
	// directory: anyone who can modify its contents can execute native code.
	// The cache never contains JavaScript or state from executions.
	CompilationCacheDir string

	CompileWorkers int    // Parallel WASM compiler workers during New (1; max 16). More workers use more memory.
	MemoryPages    uint32 // WASM linear memory in 64 KiB pages (2048).
	HeapBytes      uint64 // psychoscript's modeled reachable heap (32 MiB).
	Steps          uint64 // Interpreter steps across all polls (5 million).

	SourceBytes int // UTF-8 JavaScript source (64 KiB).
	OutputBytes int // Final JSON value (512 KiB).
	LogBytes    int // Retained console text (64 KiB).
	Depth       int // Maximum nesting of values crossing the boundary (32).

	HostBytes  int // Cumulative argument and reply bytes (8 MiB).
	MaxCalls   int // Total host calls (64).
	MaxPending int // Queued plus running host calls (64).

	MaxConcurrent int // Shared limit on concurrent compilations and executions (4).
	MaxParallel   int // Shared limit on concurrent Go handlers (8).
}

// New owns a copy of the configuration. Validate before allocating channels
// or passing values to wazero, which panics for invalid memory limits.
func (c *Config) normalize() error {
	c.Timeout = cmp.Or(c.Timeout, 5*time.Second)
	c.MemoryPages = cmp.Or(c.MemoryPages, 2048)
	c.HeapBytes = cmp.Or(c.HeapBytes, 32<<20)
	c.Steps = cmp.Or(c.Steps, 5_000_000)

	if c.Timeout < 0 {
		return fail(Budget, "Timeout must not be negative")
	}
	if c.MemoryPages > 65536 {
		return fail(Budget, "MemoryPages exceeds the wasm32 address space")
	}

	for _, limit := range []struct {
		name          string
		field         *int
		fallback, max int
	}{
		{"CompileWorkers", &c.CompileWorkers, 1, 16},
		{"SourceBytes", &c.SourceBytes, 64 << 10, wasm.FrameLimit},
		{"OutputBytes", &c.OutputBytes, 512 << 10, wasm.FrameLimit},
		{"LogBytes", &c.LogBytes, 64 << 10, wasm.FrameLimit},
		{"Depth", &c.Depth, 32, 64},
		{"HostBytes", &c.HostBytes, 8 << 20, 1 << 30},
		{"MaxCalls", &c.MaxCalls, 64, 1 << 20},
		{"MaxPending", &c.MaxPending, 64, 65536},
		{"MaxConcurrent", &c.MaxConcurrent, 4, 65536},
		{"MaxParallel", &c.MaxParallel, 8, 65536},
	} {
		value := cmp.Or(*limit.field, limit.fallback)
		if value < 1 || value > limit.max {
			return fail(Budget, "invalid "+limit.name+" limit")
		}
		*limit.field = value
	}
	return nil
}

func (c Config) guestLimits() wasm.Limits {
	return wasm.Limits{
		Steps:  c.Steps,
		Heap:   c.HeapBytes,
		Source: c.SourceBytes,
		Output: c.OutputBytes,
		Logs:   c.LogBytes,
		Depth:  c.Depth,
		Calls:  c.MaxCalls,
	}
}
