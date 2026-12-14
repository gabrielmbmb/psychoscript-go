//go:build unix

package wasm

import (
	"os"
	"path/filepath"
	"testing"
)

func TestCacheDirectory(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "cache")
	if _, err := cacheDirectory(dir); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm()&0o077 != 0 {
		t.Fatal("new cache is not private")
	}
	link := filepath.Join(root, "link")
	if err := os.Symlink(dir, link); err != nil {
		t.Fatal(err)
	}
	if _, err := cacheDirectory(link); err == nil {
		t.Fatal("accepted cache symlink")
	}
	if err := os.Chmod(dir, 0o770); err != nil {
		t.Fatal(err)
	}
	if _, err := cacheDirectory(dir); err == nil {
		t.Fatal("accepted group-writable cache")
	}
}
