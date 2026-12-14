package psychoscript

import (
	"strings"
	"testing"
)

func TestFunctions(t *testing.T) {
	functions := Functions{}
	if err := functions.Register("echo", echo); err != nil {
		t.Fatal(err)
	}
	expectKind(t, functions.Register("echo", echo), HostFailure)
	expectKind(t, functions.Register("nilFunction", nil), HostFailure)
	expectKind(t, Functions(nil).Register("f", echo), HostFailure)

	for _, name := range []string{
		"", "x.y", "__proto__", "constructor", "then", "for", "1bad", "bad\n", strings.Repeat("x", 129),
	} {
		expectKind(t, functions.Register(name, echo), HostFailure)
		_, err := Functions{name: echo}.snapshot()
		expectKind(t, err, HostFailure)
	}
}
