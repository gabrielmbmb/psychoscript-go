package psychoscript

import (
	"fmt"
	"strings"
	"testing"
)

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
		if functions[path] == nil {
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
