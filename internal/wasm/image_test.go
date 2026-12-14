package wasm

import (
	"bytes"
	"slices"
	"testing"
)

func TestImageDelta(t *testing.T) {
	base := &Image{offset: pageSize, data: bytes.Repeat([]byte{1}, 3*imageBlock)}
	after := make([]byte, 6*imageBlock)
	copy(after, base.data)
	// A zero replacing a nonzero byte is a change. Adjacent runs can
	// cross from the built-ins into newly grown pages.
	after[0] = 0
	after[len(base.data)-1] = 2
	after[len(base.data)] = 3
	after[len(after)-1] = 4
	img := Image{offset: base.offset}
	img.capture(after, base)
	want := []region{{0, imageBlock}, {2 * imageBlock, 2 * imageBlock}, {5 * imageBlock, imageBlock}}
	if !slices.Equal(img.changes, want) || img.Size() != 4*imageBlock {
		t.Fatalf("spans %v, size %d", img.changes, img.Size())
	}
	packed := slices.Concat(after[:imageBlock], after[2*imageBlock:4*imageBlock], after[5*imageBlock:])
	clear(after)
	if !bytes.Equal(img.data, packed) {
		t.Fatal("image did not retain an independent packed copy")
	}
}

func TestImageFallback(t *testing.T) {
	base := &Image{offset: pageSize, data: make([]byte, pageSize)}
	sparse := make([]byte, 2*pageSize)
	sparse[0] = 1
	fragmented := make([]byte, pageSize)
	for i := 0; i <= maxImageSpans; i++ {
		fragmented[2*i*imageBlock] = 1
	}
	for _, tc := range []struct {
		name   string
		offset uint32
		data   []byte
	}{
		{"fragmented", pageSize, fragmented},
		{"dense", pageSize, bytes.Repeat([]byte{1}, pageSize)},
		{"earlier write", 0, sparse},
		{"unaligned", pageSize, sparse[:len(sparse)-1]},
	} {
		t.Run(tc.name, func(t *testing.T) {
			img := Image{offset: tc.offset}
			input := bytes.Clone(tc.data)
			img.capture(input, base)
			clear(input)
			if img.changes != nil || !bytes.Equal(img.data, tc.data) {
				t.Fatal("expected an owned, complete suffix")
			}
		})
	}
}
