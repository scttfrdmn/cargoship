package zstdlimit

import (
	"bufio"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// repoRoot is the root of the repository, two directories up from here.
func repoRoot(t *testing.T) string {
	t.Helper()
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "go.mod")); err != nil {
		t.Fatalf("no go.mod at %s: %v", root, err)
	}
	return root
}

// sourceLines calls fn with each line of each non-test Go file of the
// repository, the nested example modules included, but this package's own.
// Directories whose name starts with "." (.git, .claude and the worktrees
// under it), vendor and testdata are not read.
func sourceLines(t *testing.T, fn func(rel string, n int, line string)) {
	t.Helper()
	root := repoRoot(t)
	self, err := filepath.Abs(".")
	if err != nil {
		t.Fatal(err)
	}
	err = filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			name := d.Name()
			if p != root && (strings.HasPrefix(name, ".") || name == "vendor" || name == "testdata" || name == "node_modules") {
				return filepath.SkipDir
			}
			if p == self {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
			return nil
		}
		f, err := os.Open(p)
		if err != nil {
			return err
		}
		defer func() { _ = f.Close() }()
		rel, _ := filepath.Rel(root, p)
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 1<<20), 1<<20)
		for n := 1; sc.Scan(); n++ {
			fn(filepath.ToSlash(rel), n, sc.Text())
		}
		return sc.Err()
	})
	if err != nil {
		t.Fatal(err)
	}
}

// TestSources_EveryZstdDecoderIsBounded pins #2303: klauspost/compress's
// decoder accepts a 512 MiB window by default and sizes its buffer to the
// window a frame declares, so a crafted or corrupt frame of 10 bytes made a
// decoder allocate 512 MiB. Every decoder is opened through this package
// (NewReader, NewForeignReader), which bounds it. One that must call
// zstd.NewReader itself, as the example modules do, which can't import an
// internal package, passes zstd.WithDecoderMaxWindow in the same call.
func TestSources_EveryZstdDecoderIsBounded(t *testing.T) {
	sourceLines(t, func(rel string, n int, line string) {
		if strings.Contains(line, "zstd.NewReader(") && !strings.Contains(line, "zstd.WithDecoderMaxWindow(") {
			t.Errorf("%s:%d opens a zstd decoder with no window bound; use zstdlimit.NewReader: %s",
				rel, n, strings.TrimSpace(line))
		}
	})
}

// TestSources_NoWriterRaisesTheWindow: ChunkWindow is the largest window
// CargoShip's writers declare, which is the library's default for every
// level (TestChunkWindow_CoversEveryEncoderLevel). A writer that set its own
// window above it would write chunks the restore then refuses, so none sets
// one.
func TestSources_NoWriterRaisesTheWindow(t *testing.T) {
	sourceLines(t, func(rel string, n int, line string) {
		if strings.Contains(line, "zstd.WithWindowSize(") {
			t.Errorf("%s:%d sets a zstd encoder window; ChunkWindow must cover it, or restores refuse its chunks: %s",
				rel, n, strings.TrimSpace(line))
		}
	})
}
