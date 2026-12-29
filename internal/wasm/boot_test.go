package wasm

import (
	"bytes"
	"context"
	"encoding/binary"
	"strings"
	"testing"

	"github.com/tetratelabs/wazero"
)

// Fail closed on a linker change that adds hidden per-instance globals.
// Wazero validates the module, but only exposes exported globals to Go.
func testBootImage(t *testing.T, engine *Engine) {
	embedded, err := loadArtifact()
	if err != nil {
		t.Fatal(err)
	}
	for sections := embedded[8:]; len(sections) > 0; {
		id := sections[0]
		size, n := binary.Uvarint(sections[1:])
		if n <= 0 || size > uint64(len(sections)-1-n) {
			t.Fatal("invalid WASM section")
		}
		section := sections[1+n : 1+n+int(size)]
		sections = sections[1+n+int(size):]
		if id == 6 { // global section: just the exported stack pointer
			if count, _ := binary.Uvarint(section); count != 1 {
				t.Fatalf("review boot state: %d WASM globals", count)
			}
		}
		if id == 8 || id == 12 {
			t.Fatalf("review boot state: unexpected start or data count section %d", id)
		}
	}

	// Recreate the trusted bootstrap independently, then compare every byte
	// above the stack with the state installed in a real execution module.
	ctx := t.Context()
	raw, err := engine.runtime.InstantiateModule(ctx, engine.module, wazero.NewModuleConfig().WithName("").WithStartFunctions("_initialize"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := raw.Close(context.Background()); err != nil {
			t.Error(err)
		}
	}()
	sp := uint32(raw.ExportedGlobal("__stack_pointer").Get())
	if sp != 2<<20 {
		t.Fatalf("review linker stack and bootstrap layout: stack pointer %#x", sp)
	}
	result, err := raw.ExportedFunction("ps_bootstrap").Call(ctx)
	if err != nil || unpack(result[0]) != engine.image.input {
		t.Fatalf("unstable boot input: %v", err)
	}
	fresh := newInstance(t, engine)
	size := raw.Memory().Size()
	t.Logf("boot: %d pages, %d bytes copied", size/pageSize, len(engine.image.data))
	want, ok := raw.Memory().Read(sp, size-sp)
	got, ok2 := fresh.module.Memory().Read(sp, size-sp)
	if !ok || !ok2 || fresh.module.Memory().Size() != size || !bytes.Equal(want, got) {
		t.Fatal("installed image differs from clean bootstrap")
	}
	if !fresh.module.Memory().WriteByte(engine.image.offset, got[engine.image.offset-sp]^0xff) {
		t.Fatal("write failed")
	}
	again := newInstance(t, engine)
	other, ok := again.module.Memory().Read(sp, size-sp)
	if !ok || !bytes.Equal(want, other) {
		t.Fatal("a guest modified the boot image")
	}
}

// A compiled image must reproduce all non-stack bytes of a separately
// compiled private module, including a moved input slot and grown memory.
func testCompiledImage(t *testing.T, engine *Engine) {
	ctx := t.Context()
	const limit = 64 << 10
	source := "let n=0;" + strings.Repeat("n += 1;\n", 4096) + "return n"
	image, d, err := engine.Compile(ctx, source, limit, false)
	if err != nil || d != nil {
		t.Fatalf("compile: %+v %v", d, err)
	}
	if image.input.size <= engine.image.input.size || image.extraPages <= engine.image.extraPages {
		t.Fatal("expected input and memory growth")
	}
	fullSize := engine.image.Size() + int(image.extraPages-engine.image.extraPages)*pageSize
	if len(image.changes) == 0 || image.Size() >= fullSize {
		t.Fatal("expected a smaller, differential program image")
	}
	cfg := wazero.NewModuleConfig().WithName("").WithStartFunctions("_initialize")
	raw, err := engine.instantiate(ctx, cfg, engine.image)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := raw.Close(context.Background()); err != nil {
			t.Error(err)
		}
	})
	res, err := raw.Exchange(ctx, Request{compile: &compileRequest{Source: source, MaxSourceBytes: limit}})
	if err != nil || res.Status != compiled || image.input != raw.input {
		t.Fatalf("compile-only exchange: %s %v", res.Status, err)
	}
	mem := raw.module.Memory()
	sp := uint32(raw.module.ExportedGlobal("__stack_pointer").Get())
	want, ok := mem.Read(sp, mem.Size()-sp)
	if !ok {
		t.Fatal("read compiled module")
	}
	for range 2 {
		fresh, err := engine.Instantiate(ctx, image)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := fresh.Close(context.Background()); err != nil {
				t.Error(err)
			}
		})
		other := fresh.module.Memory()
		got, ok := other.Read(sp, mem.Size()-sp)
		if !ok || other.Size() != mem.Size() || !bytes.Equal(got, want) {
			t.Fatal("compiled image differs from independent compilation")
		}
		opts := testStart("").Start.RunOptions
		res, err := fresh.Exchange(ctx, Request{Run: &opts})
		for err == nil && res.Status == Ready {
			res, err = fresh.Exchange(ctx, Request{})
		}
		if err != nil || res.Status != Done || string(res.Value) != "4096" {
			t.Fatalf("compiled execution: %s %s %v", res.Status, res.Value, err)
		}
		if err := fresh.Close(ctx); err != nil {
			t.Fatal(err)
		}
	}
}
