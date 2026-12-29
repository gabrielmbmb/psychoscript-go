package psychoscript

import (
	"context"
	"encoding/json"
	"maps"
	"slices"
	"sync/atomic"

	"github.com/gabrielmbmb/psychoscript-go/internal/wasm"
)

// Call is the host-call metadata supplied to a [Function].
type Call struct {
	// Key is stable across suspend and resume for the same host call.
	Key string

	suspending *atomic.Bool
}

// Suspending reports whether the current run is being suspended.
func (c Call) Suspending() bool {
	return c.suspending != nil && c.suspending.Load()
}

// Function is a Go callback exposed to JavaScript. It receives at most one
// JSON argument and returns one JSON value. A call with no arguments supplies
// null. Callbacks may run concurrently and must honor cancellation and transfer
// ownership of the returned bytes. Returning a [HostError] rejects the
// promise with its visible error fields; other errors, panics and invalid JSON
// replies reject with "host function failed".
type Function func(ctx context.Context, call Call, args json.RawMessage) (json.RawMessage, error)

// HostError is returned by a callback to reject its JavaScript promise with
// a catchable error. Message is the error text seen by the program; Kind and
// Suggestions annotate the host failure for the interpreter.
type HostError struct {
	Kind        string
	Message     string
	Suggestions []string
}

func (e HostError) Error() string {
	if e.Message != "" {
		return e.Message
	}
	if e.Kind != "" {
		return e.Kind
	}
	return "host function failed"
}

// IdempotentFunction is a callback that may be suspended while a call is
// pending when Idempotent reports true for its arguments. On resume, Invoke is
// called again with the same Call.Key and arguments.
type IdempotentFunction struct {
	Invoke     Function
	Idempotent func(args json.RawMessage) bool
}

// DurableCall is the metadata supplied to a [DurableFunction]'s Wait and
// Cancel callbacks.
type DurableCall struct {
	Call
	Args json.RawMessage
}

// DurableFunction is work that survives suspension without repeating side
// effects. Start runs once and returns JSON stored in the snapshot. Wait runs
// again after resume to obtain the result. Cancel is intended to run when a
// run ends without consuming the result; the current WASM bridge drops pending
// cancellation work because upstream cannot wait for host I/O on wasm32.
type DurableFunction struct {
	Start  Function
	Wait   func(ctx context.Context, call DurableCall, state json.RawMessage) (json.RawMessage, error)
	Cancel func(ctx context.Context, call DurableCall, state json.RawMessage) error
}

// Globals maps top-level JavaScript global names to a [Function],
// [IdempotentFunction], [DurableFunction], or nested [Namespace].
type Globals map[string]any

// Namespace maps JavaScript property names to callbacks or nested namespaces.
type Namespace map[string]any

const (
	hostKindFunction   = ""
	hostKindIdempotent = "idempotent"
	hostKindDurable    = "durable"

	maxFunctions      = 1024
	maxNamespaceDepth = 32
)

// validIdentifier reports whether name is an ASCII JavaScript identifier that
// can be used as a global path segment: one to 128 letters, digits, '_' or
// '$', not starting with a digit. Checking bytes by hand avoids linking regexp
// into every consumer binary; the compiled package costs about 240 KiB.
func validIdentifier(name string) bool {
	if len(name) == 0 || len(name) > 128 {
		return false
	}
	for i := range len(name) {
		c := name[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c == '_', c == '$':
		case i > 0 && c >= '0' && c <= '9':
		default:
			return false
		}
	}
	return true
}

func reserved(name string) bool {
	switch name {
	// Don't shadow the prototype or make the namespace a thenable.
	case "__proto__", "prototype", "constructor", "then", "toString", "valueOf",
		"hasOwnProperty", "toLocaleString", "isPrototypeOf", "propertyIsEnumerable",
		"__defineGetter__", "__defineSetter__", "__lookupGetter__", "__lookupSetter__":
		return true
	// JavaScript keywords and strict-mode bindings.
	case "arguments", "eval", "await", "break", "case", "catch", "class", "const",
		"continue", "debugger", "default", "delete", "do", "else", "enum", "export",
		"extends", "false", "finally", "for", "function", "if", "implements", "import",
		"in", "instanceof", "interface", "let", "new", "null", "package", "private",
		"protected", "public", "return", "static", "super", "switch", "this", "throw",
		"true", "try", "typeof", "var", "void", "while", "with", "yield":
		return true
	default:
		return false
	}
}

type hostFunction struct {
	kind       string
	invoke     Function
	idempotent func(args json.RawMessage) bool
	durable    DurableFunction
}

// functionSet is the flat path table used by the scheduler for one run.
type functionSet map[string]hostFunction

// snapshot validates globals and returns both the flat path table used by the
// scheduler and the binding tree sent to the guest.
func (g Globals) snapshot() (functionSet, []wasm.Binding, error) {
	if len(g) == 0 {
		return nil, nil, nil
	}
	functions := make(functionSet)
	count := 0
	bindings, err := snapshotNamespace(map[string]any(g), "", 0, functions, &count)
	if err != nil {
		return nil, nil, err
	}
	return functions, bindings, nil
}

func asFunction(value any) (Function, bool) {
	switch fn := value.(type) {
	case Function:
		return fn, fn != nil
	case func(context.Context, Call, json.RawMessage) (json.RawMessage, error):
		return Function(fn), fn != nil
	default:
		return nil, false
	}
}

func asHostFunction(value any) (hostFunction, bool) {
	switch value := value.(type) {
	case IdempotentFunction:
		if value.Invoke == nil || value.Idempotent == nil {
			return hostFunction{}, false
		}
		return hostFunction{kind: hostKindIdempotent, invoke: value.Invoke, idempotent: value.Idempotent}, true
	case *IdempotentFunction:
		if value == nil || value.Invoke == nil || value.Idempotent == nil {
			return hostFunction{}, false
		}
		return asHostFunction(*value)
	case DurableFunction:
		if value.Start == nil || value.Wait == nil || value.Cancel == nil {
			return hostFunction{}, false
		}
		return hostFunction{kind: hostKindDurable, durable: value}, true
	case *DurableFunction:
		if value == nil || value.Start == nil || value.Wait == nil || value.Cancel == nil {
			return hostFunction{}, false
		}
		return asHostFunction(*value)
	default:
		fn, ok := asFunction(value)
		if !ok {
			return hostFunction{}, false
		}
		return hostFunction{invoke: fn}, true
	}
}

func snapshotNamespace(entries map[string]any, prefix string, depth int, functions functionSet, count *int) ([]wasm.Binding, error) {
	if depth > maxNamespaceDepth {
		return nil, fail(HostFailure, "namespace depth limit exceeded")
	}
	if len(entries) == 0 {
		return nil, fail(HostFailure, "empty namespace")
	}
	names := slices.Sorted(maps.Keys(entries))
	bindings := make([]wasm.Binding, 0, len(names))
	for _, name := range names {
		if !validIdentifier(name) || reserved(name) {
			return nil, fail(HostFailure, "invalid global name")
		}
		path := name
		if prefix != "" {
			path = prefix + "." + name
		}
		switch value := entries[name].(type) {
		case Namespace:
			children, err := snapshotNamespace(map[string]any(value), path, depth+1, functions, count)
			if err != nil {
				return nil, err
			}
			bindings = append(bindings, wasm.Binding{Name: name, Namespace: children})
		default:
			fn, ok := asHostFunction(value)
			if !ok {
				return nil, fail(HostFailure, "invalid global binding")
			}
			*count++
			if *count > maxFunctions {
				return nil, fail(Budget, "too many registered functions")
			}
			if _, exists := functions[path]; exists {
				return nil, fail(HostFailure, "duplicate global binding")
			}
			functions[path] = fn
			binding := wasm.Binding{Name: name, Kind: fn.kind}
			bindings = append(bindings, binding)
		}
	}
	return bindings, nil
}
