package extraction

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/klauspost/compress/zstd"

	"github.com/scttfrdmn/cargoship/internal/zstdlimit"
)

// totalAlloc returns the bytes fn allocated.
func totalAlloc(fn func()) uint64 {
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	fn()
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc
}

// extractZst runs an extraction of archive, a .tar.zst, into a new
// directory, which it returns.
func extractZst(t *testing.T, archive []byte) (string, error) {
	t.Helper()
	out := filepath.Join(t.TempDir(), "out")
	e, err := NewExtractor(&ExtractorConfig{S3Client: &mockS3Client{body: io.NopCloser(bytes.NewReader(archive))},
		Bucket: "b", Key: "archive.tar.zst", OutputDir: out})
	if err != nil {
		t.Fatal(err)
	}
	_, err = e.Extract(context.Background())
	return out, err
}

// TestExtract_AnArchiveDeclaringAHugeWindowFailsFast pins #2303 for an
// archive a user migrates: one whose frame declares a 512 MiB window, as
// the 10-byte frame of #2303 does, made the decoder allocate 512 MiB before
// it decoded anything. It now fails at once, naming the window and what to
// do, without the allocation.
func TestExtract_AnArchiveDeclaringAHugeWindowFailsFast(t *testing.T) {
	crafted := []byte{0x28, 0xb5, 0x2f, 0xfd, 0x00, 0x98, 0x09, 0x00, 0x00, 'x'}
	var err error
	alloc := totalAlloc(func() { _, err = extractZst(t, crafted) })
	t.Logf("the extraction allocated %d MiB: %v", alloc>>20, err)
	if err == nil {
		t.Fatal("an archive that holds no tar extracted")
	}
	for _, want := range []string{"512 MiB zstd window", "above the 128 MiB", "zstd -d --long=31"} {
		if !bytes.Contains([]byte(err.Error()), []byte(want)) {
			t.Errorf("the error doesn't say %q: %v", want, err)
		}
	}
	if !errors.Is(err, zstd.ErrWindowSizeExceeded) && !errors.Is(err, zstd.ErrDecoderSizeExceeded) {
		t.Errorf("the error doesn't wrap the decoder's: %v", err)
	}
	if alloc >= 64<<20 {
		t.Errorf("the extraction allocated %d MiB for a 10-byte archive", alloc>>20)
	}
}

// TestExtract_AnArchiveWithALongWindowStillMigrates: an archive written
// with a window above the one CargoShip writes, as `zstd --long` or the
// --ultra levels write one, still extracts. Migration has its own bound
// (zstdlimit.ForeignWindow), not the chunks'.
func TestExtract_AnArchiveWithALongWindowStillMigrates(t *testing.T) {
	var buf bytes.Buffer
	enc, err := zstd.NewWriter(&buf, zstd.WithWindowSize(32<<20), zstd.WithEncoderConcurrency(1))
	if err != nil {
		t.Fatal(err)
	}
	tw := tar.NewWriter(enc)
	content := bytes.Repeat([]byte("cargoship-test 2303 migrated\n"), 40000) // more than a block, so it streams
	if err := tw.WriteHeader(&tar.Header{Name: "a.txt", Mode: 0o644, Size: int64(len(content))}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(content); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := enc.Close(); err != nil {
		t.Fatal(err)
	}
	if w, ok := zstdlimit.FrameWindow(buf.Bytes()); !ok || w != 32<<20 {
		t.Fatalf("the archive doesn't declare a 32 MiB window: %d", w)
	}

	out, err := extractZst(t, buf.Bytes())
	if err != nil {
		t.Fatalf("a 32 MiB window archive didn't extract: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(out, "a.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(content, got) {
		t.Errorf("a.txt extracted as %d bytes, want %d", len(got), len(content))
	}
}
