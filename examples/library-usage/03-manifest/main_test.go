package main

import (
	"archive/tar"
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/klauspost/compress/zstd"
)

// writeChunk writes a .tar.zst chunk holding one member, name, with content,
// and returns its path.
func writeChunk(t *testing.T, name string, content []byte) string {
	t.Helper()
	var raw bytes.Buffer
	tw := tar.NewWriter(&raw)
	if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(content))}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(content); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	zw, err := zstd.NewWriter(&out)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := zw.Write(raw.Bytes()); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "chunk-0.tar.zst")
	if err := os.WriteFile(path, out.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// TestExtractFileFromChunk_RefusesAMemberOfAnotherSize pins the walk's size
// check (cargoship#3140, the #3148 review, round 6): a member whose header
// records another size than the manifest holds other bytes than the
// manifest records, so the example refuses it, as the library-api page's
// extractFile does, and writes nothing. One of the recorded size is written.
func TestExtractFileFromChunk_RefusesAMemberOfAnotherSize(t *testing.T) {
	content := []byte("cargoship notes\n")
	chunk := writeChunk(t, "data/notes.txt", content)
	for _, tc := range []struct {
		name string
		size int64
		want string // "" for a file written
	}{
		{"the recorded size", int64(len(content)), ""},
		{"a smaller recorded size", int64(len(content)) - 1, "the archive holds 16 bytes, but the manifest records 15"},
		{"a larger recorded size", int64(len(content)) + 1, "the archive holds 16 bytes, but the manifest records 17"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := t.TempDir()
			path, err := extractFileFromChunk(chunk, "data/notes.txt", out, tc.size)
			if tc.want != "" {
				if err == nil || !strings.Contains(err.Error(), tc.want) {
					t.Fatalf("got %v, want an error containing %q", err, tc.want)
				}
				if entries, _ := os.ReadDir(out); len(entries) != 0 {
					t.Errorf("wrote %d file(s), want none", len(entries))
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			got, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(got, content) {
				t.Errorf("wrote %q, want %q", got, content)
			}
		})
	}
}
