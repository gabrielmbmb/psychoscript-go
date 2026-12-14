package psychoscript

import (
	"context"
	"errors"
	"fmt"

	"github.com/gabrielmbmb/psychoscript-go/internal/wasm"
)

// ErrClosed is returned by compilation and execution once shutdown has begun.
var ErrClosed = errors.New("psychoscript: runtime closed")

// Kind classifies a failure independently of its diagnostic message.
type Kind string

const (
	Compile     Kind = "compile"  // Invalid or unsupported source.
	JavaScript  Kind = "js"       // Uncaught JavaScript error.
	HostFailure Kind = "host"     // Invalid registration or uncaught host function rejection.
	Budget      Kind = "budget"   // Invalid or exceeded resource limit.
	Canceled    Kind = "canceled" // Cancellation or deadline expiry.
	Protocol    Kind = "protocol" // Invalid bridge message or transition.
	Trap        Kind = "trap"     // WASM engine failure or trap.
)

// Error describes a failed execution. Code and one-based source coordinates
// are provided when available. Use errors.Is to identify context errors.
type Error struct {
	Kind    Kind   `json:"kind"`
	Message string `json:"message"`
	Code    string `json:"code,omitempty"`
	Line    uint32 `json:"line,omitempty"`
	Column  uint32 `json:"column,omitempty"`
	cause   error
}

func (e *Error) Error() string {
	if e.Line != 0 {
		return fmt.Sprintf("%s at %d:%d: %s", e.Kind, e.Line, e.Column, e.Message)
	}
	return string(e.Kind) + ": " + e.Message
}

func (e *Error) Unwrap() error { return e.cause }

func fail(kind Kind, message string) error {
	return &Error{Kind: kind, Message: message}
}

func canceled(ctx context.Context) error {
	err := ctx.Err()
	return &Error{Kind: Canceled, Message: err.Error(), cause: err}
}

// An interrupted WASM call can surface as an engine error. Prefer the
// context error so callers can reliably check cancellation with errors.Is.
func wasmError(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return canceled(ctx)
	}
	kind := Trap
	switch {
	case errors.Is(err, wasm.ErrFrameSize):
		kind = Budget
	case errors.Is(err, wasm.ErrProtocol):
		kind = Protocol
	}
	return &Error{Kind: kind, Message: err.Error(), cause: err}
}

func diagnosticError(d *wasm.Diagnostic) error {
	return &Error{
		Kind:    Kind(d.Kind),
		Message: d.Message,
		Code:    d.Code,
		Line:    d.Line,
		Column:  d.Column,
	}
}
