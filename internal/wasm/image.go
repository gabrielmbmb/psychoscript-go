package wasm

import (
	"bytes"
	"slices"

	"github.com/tetratelabs/wazero/api"
)

// Image is an immutable, module-relative memory snapshot. It describes either
// the built-ins alone or the built-ins and one unexecuted compiled program.
// Only prepare can create one. Never capture memory from an execution.
type Image struct {
	offset     uint32
	data       []byte
	changes    []region // relative spans in data order; nil for a complete suffix
	extraPages uint32
	input      region
}

// Size returns the number of retained linear-memory bytes.
func (b *Image) Size() int { return len(b.data) }

const (
	imageBlock    = 128
	maxImageSpans = 128
)

// The built-ins have one complete suffix. Programs usually change only a
// few short runs within it. Keep the runs packed into one owned allocation.
// Fall back to the full suffix for different layouts or fragmented images.
func (b *Image) capture(after []byte, base *Image) {
	if base != nil && b.offset == base.offset && len(after) >= len(base.data) &&
		len(after)%imageBlock == 0 && len(base.data)%imageBlock == 0 {
		b.changes, b.data = imageDelta(after, base.data)
	}
	if b.changes == nil {
		b.data = bytes.Clone(after)
	}
}

// Growth beyond the built-ins starts at zero in every new WASM memory.
// Count before copying so neither a full image nor a guest view is retained.
func imageDelta(after, base []byte) ([]region, []byte) {
	var zero [imageBlock]byte
	var spans [maxImageSpans]region
	n, total := 0, 0
	for off := 0; off < len(after); off += imageBlock {
		original := zero[:]
		if off < len(base) {
			original = base[off : off+imageBlock]
		}
		if bytes.Equal(after[off:off+imageBlock], original) {
			continue
		}
		if n > 0 && spans[n-1].end() == uint64(off) {
			spans[n-1].size += imageBlock
		} else {
			if n == len(spans) {
				return nil, nil
			}
			spans[n] = region{uint32(off), imageBlock}
			n++
		}
		total += imageBlock
	}
	// No savings if the 8-byte descriptors eat up the skipped bytes.
	if n == 0 || total+8*n >= len(after) {
		return nil, nil
	}
	data := make([]byte, 0, total)
	for _, r := range spans[:n] {
		data = append(data, after[r.ptr:r.end()]...)
	}
	return slices.Clone(spans[:n]), data
}

func (b *Image) restore(mem api.Memory, base *Image) bool {
	if len(b.changes) == 0 {
		return mem.Write(b.offset, b.data)
	}
	if !mem.Write(base.offset, base.data) {
		return false
	}
	data := b.data
	for _, r := range b.changes {
		if !mem.Write(b.offset+r.ptr, data[:r.size]) {
			return false
		}
		data = data[r.size:]
	}
	return true
}
