package psychoscript

import (
	"fmt"
	"os"
	"testing"
)

var testCompilationCacheDir string

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "psychoscript-test-cache-")
	if err != nil {
		fmt.Fprintf(os.Stderr, "create test cache: %v\n", err)
		os.Exit(1)
	}
	testCompilationCacheDir = dir
	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}
