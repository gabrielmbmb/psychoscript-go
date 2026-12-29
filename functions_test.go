package psychoscript

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func TestValidIdentifier(t *testing.T) {
	for _, name := range []string{
		"a", "$", "_", "a1", "a_$9", "Tools", strings.Repeat("x", 128),
	} {
		if !validIdentifier(name) {
			t.Errorf("validIdentifier(%q) = false", name)
		}
	}
	for _, name := range []string{
		"", "1", "1a", "-", "a-b", "a.b", "a b", "a\n", "é", strings.Repeat("x", 129),
	} {
		if validIdentifier(name) {
			t.Errorf("validIdentifier(%q) = true", name)
		}
	}
}

func TestGlobals(t *testing.T) {
	globals := Globals{
		"echo": echo,
		"tools": Namespace{
			"read": echo,
			"nested": Namespace{
				"write": echo,
			},
		},
	}
	functions, bindings, err := globals.snapshot()
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"echo", "tools.read", "tools.nested.write"} {
		if _, ok := functions[path]; !ok {
			t.Errorf("missing function at %q", path)
		}
	}
	if len(functions) != 3 || len(bindings) != 2 || bindings[0].Name != "echo" || bindings[1].Name != "tools" {
		t.Fatalf("unexpected snapshot: %d functions, %+v", len(functions), bindings)
	}
	if len(bindings[1].Namespace) != 2 || bindings[1].Namespace[0].Name != "nested" || bindings[1].Namespace[0].Namespace[0].Name != "write" {
		t.Fatalf("unexpected namespace tree: %+v", bindings[1].Namespace)
	}

	if functions, bindings, err := (Globals)(nil).snapshot(); err != nil || functions != nil || bindings != nil {
		t.Fatalf("nil globals: %v, %v, %v", functions, bindings, err)
	}

	for _, name := range []string{
		"", "x.y", "__proto__", "constructor", "then", "for", "1bad", "bad\n", strings.Repeat("x", 129),
	} {
		_, _, err := (Globals{name: echo}).snapshot()
		expectKind(t, err, HostFailure)
	}
	for _, value := range []any{
		Function(nil), nil, 1, Globals{"nested": echo}, Namespace{}, Namespace{"n": Namespace{}},
	} {
		_, _, err := (Globals{"f": value}).snapshot()
		expectKind(t, err, HostFailure)
	}

	many := Globals{}
	for i := range maxFunctions + 1 {
		many[fmt.Sprintf("f%d", i)] = echo
	}
	_, _, err = many.snapshot()
	expectKind(t, err, Budget)

	deep := any(echo)
	for range maxNamespaceDepth + 1 {
		deep = Namespace{"n": deep}
	}
	_, _, err = (Globals{"root": deep}).snapshot()
	expectKind(t, err, HostFailure)
}

func TestHostFunctionKinds(t *testing.T) {
	idempotent := func(json.RawMessage) bool { return true }
	durable := DurableFunction{
		Start: echo,
		Wait: func(_ context.Context, _ DurableCall, state json.RawMessage) (json.RawMessage, error) {
			return state, nil
		},
		Cancel: func(context.Context, DurableCall, json.RawMessage) error { return nil },
	}
	globals := Globals{
		"idempotent": IdempotentFunction{Invoke: echo, Idempotent: idempotent},
		"durable":    durable,
	}
	functions, bindings, err := globals.snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if fn := functions["idempotent"]; fn.kind != "idempotent" || fn.idempotent == nil || fn.invoke == nil {
		t.Fatalf("idempotent binding = %+v", fn)
	}
	if fn := functions["durable"]; fn.kind != "durable" || fn.durable.Start == nil || fn.durable.Wait == nil || fn.durable.Cancel == nil {
		t.Fatalf("durable binding = %+v", fn)
	}
	kinds := make(map[string]string)
	for _, binding := range bindings {
		kinds[binding.Name] = binding.Kind
	}
	if kinds["idempotent"] != "idempotent" || kinds["durable"] != "durable" {
		t.Fatalf("binding kinds = %+v", bindings)
	}

	for _, invalid := range []any{
		IdempotentFunction{Invoke: echo},
		IdempotentFunction{Idempotent: idempotent},
		DurableFunction{Start: echo, Wait: durable.Wait},
		DurableFunction{Start: echo, Cancel: durable.Cancel},
	} {
		_, _, err := (Globals{"f": invalid}).snapshot()
		expectKind(t, err, HostFailure)
	}
}
