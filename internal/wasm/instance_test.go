package wasm

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/tetratelabs/wazero"
)

func TestReactor(t *testing.T) {
	engine, err := NewEngine(t.Context(), 2048, 1, "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := engine.Close(context.Background()); err != nil {
			t.Error(err)
		}
	})
	for _, fn := range engine.module.ImportedFunctions() {
		t.Log(fn.Import())
	}
	for name, fn := range engine.module.ExportedFunctions() {
		t.Log(name, fn.ParamTypes(), fn.ResultTypes())
	}
	t.Log("memory pages", engine.module.ExportedMemories()["memory"].Min())

	t.Run("boot image", func(t *testing.T) { testBootImage(t, engine) })
	t.Run("compiled image", func(t *testing.T) { testCompiledImage(t, engine) })
	t.Run("memory isolation", func(t *testing.T) { testMemoryIsolation(t, engine) })
	t.Run("busy exchange", func(t *testing.T) { testInterrupt(t, engine) })
	t.Run("malformed", func(t *testing.T) { testMalformed(t, engine) })
	for _, tc := range []struct {
		source string
		calls  int
		want   string
	}{
		{"return 6*7", 0, "42"},
		{"return await f(21)", 1, "42"},
		{"return await Promise.all([f(21),f(1)])", 2, "[42,2]"},
	} {
		t.Run(tc.source, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			instance := newInstance(t, engine)

			// Collect every new call across self-wakes, stopping at a real
			// host wait or the terminal response.
			advance := func(req Request) Response {
				t.Helper()
				var calls []Call
				for {
					res, err := instance.Exchange(ctx, req)
					if err != nil {
						t.Fatal(err)
					}
					if res.Error != nil {
						t.Fatalf("guest failed: %+v", res.Error)
					}
					calls = append(calls, res.Calls...)
					if res.Status != Ready {
						res.Calls = calls
						return res
					}
					req = Request{} // poll
				}
			}

			res := advance(testStart(tc.source))
			if len(res.Calls) != tc.calls {
				t.Fatalf("got %d calls before first reply, want %d", len(res.Calls), tc.calls)
			}
			for _, c := range slices.Backward(res.Calls) {
				if res.Status != Waiting {
					t.Fatalf("expected waiting, got %s", res.Status)
				}
				value := jsontext.Value("42")
				if string(c.Arg) == "1" {
					value = jsontext.Value("2")
				}
				res = advance(resolve(c.ID, value))
			}
			if res.Status != Done || string(res.Value) != tc.want {
				t.Fatalf("got %s %s, want done %s", res.Status, res.Value, tc.want)
			}
		})
	}
}

func newInstance(t *testing.T, engine *Engine) *Instance {
	t.Helper()
	instance, err := engine.Instantiate(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := instance.Close(context.Background()); err != nil {
			t.Error(err)
		}
	})
	return instance
}

func testStart(source string) Request {
	opts := RunOptions{
		Globals: []Binding{{Name: "f"}},
		Run:     "test",
		Limits: Limits{
			Steps: 5_000_000, Heap: 32 << 20, Source: 64 << 10,
			Output: 512 << 10, Logs: 4096, Depth: 32, Calls: 64,
		},
	}
	return Request{Start: &Start{Source: source, RunOptions: opts}}
}

func testMemoryIsolation(t *testing.T, engine *Engine) {
	// Write into an extra page, outside initialized data and the Rust stack.
	// The following fresh instance must not see the page or its contents.
	first := newInstance(t, engine)
	mem := first.module.Memory()
	initial := mem.Size()
	if _, ok := mem.Grow(1); !ok || !mem.WriteByte(initial, 0x7f) {
		t.Fatal("cannot dirty extra page")
	}
	if err := first.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(engine.memory) == 0 {
		t.Fatal("wazero did not return the released buffer")
	}
	next := newInstance(t, engine).module.Memory()
	if next.Size() != initial {
		t.Fatal("growth leaked into new instance")
	}
	if _, ok := next.Grow(1); !ok {
		t.Fatal("cannot grow new memory")
	}
	if b, ok := next.ReadByte(initial); !ok || b != 0 {
		t.Fatal("new page was not zeroed")
	}
}

func testInterrupt(t *testing.T, engine *Engine) {
	// Freeze the guest clock so the normal 1 ms self-wake never fires.
	// A single real ps_exchange must be interrupted externally by wazero.
	cfg := wazero.NewModuleConfig().
		WithName("").
		WithStartFunctions("_initialize").
		WithNanotime(func() int64 { return 1 }, 1)
	instance, err := engine.instantiate(t.Context(), cfg, engine.image)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := instance.Close(context.Background()); err != nil {
			t.Error(err)
		}
	})

	req := testStart("while(true){}")
	req.Start.Limits.Steps = 10_000_000_000
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	_, err = instance.Exchange(ctx, req)
	if ctx.Err() != context.DeadlineExceeded || err == nil || !instance.module.IsClosed() {
		t.Fatalf("expected interrupted instance: %v", err)
	}
}

func testMalformed(t *testing.T, engine *Engine) {
	duplicate := testStart("return 1")
	duplicate.Start.Globals = []Binding{{Name: "f"}, {Name: "f"}}
	encoded, err := duplicate.encode()
	if err != nil {
		t.Fatal(err)
	}
	for _, input := range []string{
		"{", `"poll"`, `{"resolve":[{"error":{"id":"unknown"}}]}`, string(encoded.tail),
	} {
		instance := newInstance(t, engine)
		res, err := instance.transfer(t.Context(), inputFrame{tail: []byte(input)})
		if err != nil || res.Error == nil || res.Error.Kind != "protocol" {
			t.Fatalf("expected protocol failure for %s; got %+v, %v", input, res, err)
		}
	}

	instance := newInstance(t, engine)
	if _, err := instance.transfer(t.Context(), inputFrame{parts: [][]byte{make([]byte, FrameLimit)}, tail: []byte("x")}); !errors.Is(err, ErrFrameSize) {
		t.Fatalf("oversized request: %v", err)
	}
}
