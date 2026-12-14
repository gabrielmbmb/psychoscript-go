package wasm

import (
	"context"
	"fmt"

	"github.com/tetratelabs/wazero/api"
)

// Instance runs exactly one program. After any error the owner must close
// the instance without making further calls into the guest.
type Instance struct {
	module   api.Module
	exchange api.Function
	reserve  api.Function // looked up only when the initial input slot is too small
	input    region
	stack    [1]uint64
	response Response
}

func (i *Instance) Close(ctx context.Context) error {
	return i.module.Close(ctx)
}

func (i *Instance) Exchange(ctx context.Context, req Request) (Response, error) {
	input, err := req.encode()
	if err != nil {
		return Response{}, err
	}
	return i.transfer(ctx, input)
}

// Keep range arithmetic wider than wasm32 addresses, including the exclusive
// end of a range ending exactly at 4 GiB.
type region struct{ ptr, size uint32 }

func unpack(v uint64) region {
	return region{uint32(v >> 32), uint32(v)}
}

func (r region) end() uint64 { return uint64(r.ptr) + uint64(r.size) }

func (r region) valid() bool {
	return r.ptr != 0 && r.size != 0 && r.size <= FrameLimit && r.end() <= 1<<32
}

func (i *Instance) transfer(ctx context.Context, input inputFrame) (Response, error) {
	n := input.size()
	if n == 0 || n > FrameLimit {
		return Response{}, ErrFrameSize
	}
	size := uint32(n)
	if size > i.input.size {
		if i.reserve == nil {
			i.reserve = i.module.ExportedFunction("ps_reserve")
		}
		i.stack[0] = uint64(size)
		if err := i.reserve.CallWithStack(ctx, i.stack[:]); err != nil {
			return Response{}, err
		}
		i.input = region{uint32(i.stack[0]), size}
		if i.stack[0] > 0xffffffff || !i.input.valid() {
			return Response{}, fmt.Errorf("%w: invalid reservation", ErrProtocol)
		}
	}
	mem := i.module.Memory()
	// Memory.Read returns a write-through view. Reserve first, write the
	// whole request, and never use this view across a guest call.
	dst, ok := mem.Read(i.input.ptr, size)
	if !ok || input.copyTo(dst) != n {
		return Response{}, fmt.Errorf("%w: input out of bounds", ErrProtocol)
	}

	i.stack[0] = uint64(size)
	if err := i.exchange.CallWithStack(ctx, i.stack[:]); err != nil {
		return Response{}, err
	}
	out := unpack(i.stack[0])
	if !out.valid() || uint64(out.ptr) < i.input.end() && uint64(i.input.ptr) < out.end() {
		return Response{}, fmt.Errorf("%w: invalid response range", ErrProtocol)
	}
	view, ok := mem.Read(out.ptr, out.size)
	if !ok {
		return Response{}, fmt.Errorf("%w: response out of bounds", ErrProtocol)
	}

	// The next exchange releases the response. Decode now, copying all
	// strings and raw JSON into Go-owned memory before any further calls.
	return i.response.decode(view)
}
