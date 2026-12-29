package wasm

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"os"
	"strings"
	"testing"
)

// TestArtifact pins the decompressed copy embedded in the binary to the
// checksum recorded next to the uncompressed artifact. `make wasm` refreshes
// both; `make verify` checks the files on disk.
func TestArtifact(t *testing.T) {
	artifact, err := loadArtifact()
	if err != nil {
		t.Fatal(err)
	}
	if len(compressedArtifact) >= len(artifact) {
		t.Fatalf("compressed artifact is %d bytes, uncompressed %d", len(compressedArtifact), len(artifact))
	}
	want, err := os.ReadFile("psychoscript.wasm.sha256")
	if err != nil {
		t.Fatal(err)
	}
	fields := strings.Fields(string(want))
	if len(fields) == 0 {
		t.Fatal("empty checksum file")
	}
	sum := sha256.Sum256(artifact)
	if got := hex.EncodeToString(sum[:]); got != fields[0] {
		t.Fatalf("embedded WASM sha256 = %s, want %s", got, fields[0])
	}
	again, err := loadArtifact()
	if err != nil || &again[0] != &artifact[0] {
		t.Fatal("artifact was decompressed more than once")
	}
}

func gzipped(t *testing.T, data []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	writer, err := gzip.NewWriterLevel(&buf, gzip.BestCompression)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := writer.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestDecompressArtifact(t *testing.T) {
	const payload = "the quick brown fox jumps over the lazy dog"
	good := gzipped(t, []byte(payload))
	got, err := decompressArtifact(good)
	if err != nil || string(got) != payload {
		t.Fatalf("round trip: %q, %v", got, err)
	}

	corrupt := bytes.Clone(good)
	corrupt[len(corrupt)/2] ^= 0xff
	shortSize := bytes.Clone(good)
	binary.LittleEndian.PutUint32(shortSize[len(shortSize)-4:], uint32(len(payload)-1))
	longSize := bytes.Clone(good)
	binary.LittleEndian.PutUint32(longSize[len(longSize)-4:], uint32(len(payload)+1))
	huge := bytes.Clone(good)
	binary.LittleEndian.PutUint32(huge[len(huge)-4:], maxArtifactBytes+1)
	zero := bytes.Clone(good)
	binary.LittleEndian.PutUint32(zero[len(zero)-4:], 0)

	for _, tc := range []struct {
		name string
		data []byte
	}{
		{"empty", nil},
		{"short", good[:17]},
		{"not gzip", bytes.Repeat([]byte("not gzip"), 8)},
		{"bad magic", append(bytes.Repeat([]byte{0}, 28), 10, 0, 0, 0)},
		{"corrupt", corrupt},
		{"declared smaller", shortSize},
		{"declared larger", longSize},
		{"declared huge", huge},
		{"declared zero", zero},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := decompressArtifact(tc.data); err == nil {
				t.Fatal("expected an error")
			}
		})
	}
}
