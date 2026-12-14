package wasm

import (
	"context"
	"testing"
)

// BenchmarkInstantiate measures module, table, memory and boot image setup
// plus teardown, without parsing or executing any user JS.
func BenchmarkInstantiate(b *testing.B) {
	ctx := b.Context()
	e, err := NewEngine(ctx, 2048, 1, "")
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() {
		if err := e.Close(context.Background()); err != nil {
			b.Error(err)
		}
	})
	b.ReportAllocs()
	for b.Loop() {
		instance, err := e.Instantiate(ctx, nil)
		if err != nil {
			b.Fatal(err)
		}
		if err := instance.Close(ctx); err != nil {
			b.Fatal(err)
		}
	}
}
