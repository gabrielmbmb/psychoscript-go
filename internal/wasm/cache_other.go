//go:build !unix

package wasm

import "os"

// Unix ownership and mode bits don't represent ACLs on these systems.
// The application must supply a directory protected by the OS.
func privateDirectory(os.FileInfo) bool { return true }
