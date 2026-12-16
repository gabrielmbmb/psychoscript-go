package psychoscript

import (
	"context"
	"encoding/json"
	"maps"
	"regexp"
	"slices"

	"github.com/gabrielmbmb/psychoscript-go/internal/wasm"
)

// Function is a Go callback exposed to JavaScript. It takes at most one JSON
// argument and returns one JSON value. A call with no arguments supplies null.
// Callbacks may run concurrently and must honor cancellation and transfer
// ownership of the returned bytes. Returning a [HostError] rejects the
// JavaScript promise with its message; other errors, panics and invalid JSON
// replies reject with "host function failed".
type Function func(context.Context, json.RawMessage) (json.RawMessage, error)

// HostError is returned by a [Function] to reject its JavaScript promise with
// a catchable error carrying Message. Other Go errors do not expose their text
// to the program.
type HostError struct {
	Message string
}

func (e HostError) Error() string { return e.Message }

// Globals maps top-level JavaScript global names to a [Function] or a
// [Namespace]. Pass nil if the program needs no host globals.
type Globals map[string]any

// Namespace maps JavaScript property names to [Function] or nested [Namespace]
// values. It is exposed to JavaScript as an object.
type Namespace map[string]any

const (
	maxFunctions      = 1024
	maxNamespaceDepth = 32
)

var identifier = regexp.MustCompile(`^[a-zA-Z_$][a-zA-Z0-9_$]{0,127}$`)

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

// functionSet is the flat path table used by the scheduler for one run.
type functionSet map[string]Function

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
	case func(context.Context, json.RawMessage) (json.RawMessage, error):
		return Function(fn), fn != nil
	default:
		return nil, false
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
		if !identifier.MatchString(name) || reserved(name) {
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
			fn, ok := asFunction(value)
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
			bindings = append(bindings, wasm.Binding{Name: name})
		}
	}
	return bindings, nil
}
