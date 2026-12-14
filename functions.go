package psychoscript

import (
	"context"
	"encoding/json"
	"regexp"
)

// Function is a Go callback exposed to JavaScript. It takes one JSON argument
// and returns one JSON value. Callbacks may run concurrently and must honor
// cancellation and transfer ownership of the returned bytes. Errors and panics
// reject the JavaScript promise without exposing private details.
type Function func(context.Context, json.RawMessage) (json.RawMessage, error)

// Functions maps case-sensitive names to the callbacks available on the
// JavaScript host object for one execution.
type Functions map[string]Function

const maxFunctions = 1024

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

// Register adds a handler to a non-nil map without overwriting an existing
// key. Names must be non-reserved ASCII identifiers of at most 128 bytes.
func (functions Functions) Register(name string, fn Function) error {
	if functions == nil || fn == nil || !identifier.MatchString(name) || reserved(name) {
		return fail(HostFailure, "invalid function registration")
	}
	if _, exists := functions[name]; exists {
		return fail(HostFailure, "duplicate function registration")
	}
	if len(functions) >= maxFunctions {
		return fail(Budget, "too many registered functions")
	}
	functions[name] = fn
	return nil
}

// Validate even when the caller constructed the map without Register.
func (functions Functions) snapshot() (Functions, error) {
	if len(functions) > maxFunctions {
		return nil, fail(Budget, "too many registered functions")
	}
	if len(functions) == 0 {
		return nil, nil
	}
	snapshot := make(Functions, len(functions))
	for name, fn := range functions {
		if err := snapshot.Register(name, fn); err != nil {
			return nil, err
		}
	}
	return snapshot, nil
}
