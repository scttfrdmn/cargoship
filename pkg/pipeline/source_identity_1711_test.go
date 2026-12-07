package pipeline

import (
	"archive/tar"
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/chunking"
)

const secretContent1711 = "cargoship-test 1711 SECRET CONTENT"

// scannedFile1711 scans src with the scanner and returns the file it found at
// rel, as the archiver gets it.
func scannedFile1711(t *testing.T, src, rel string) chunking.File {
	t.Helper()
	want := filepath.ToSlash(filepath.Join(src, filepath.FromSlash(rel)))
	var found *chunking.File
	_ = captureStderr(t, func() {
		output := make(chan *Job, 10)
		s, err := NewScannerStage(&ScannerConfig{RootPath: src, Workers: 1}, output, nil)
		require.NoError(t, err)
		require.NoError(t, s.Start(context.Background()))
		for job := range output {
			for _, f := range job.Chunk.Files {
				if f.Path == want {
					found = &f
				}
			}
		}
		require.NoError(t, s.Stop())
	})
	require.NotNil(t, found, "the scan finds %s", want)
	return *found
}

// archive1711 runs the archiver on a chunk of file, under SourcePath src, and
// returns what it archived and the errors it reported.
func archive1711(t *testing.T, src string, file chunking.File) (archived string, said string) {
	t.Helper()
	stage, err := NewArchiverStage(&ArchiverConfig{Workers: 1, CompressionType: "zstd", SourcePath: src},
		make(chan *Job, 1), make(chan *Job, 1))
	require.NoError(t, err)
	defer func() { _ = stage.Stop() }()

	job := &Job{ID: 0, Chunk: chunking.Chunk{ID: 0, TotalSize: file.Size, FileCount: 1, Files: []chunking.File{file}}}
	perr := stage.Process(context.Background(), job)
	var body []byte
	var readErr error
	if job.Archive != nil {
		raw, rerr := io.ReadAll(job.Archive)
		_ = job.Archive.Close()
		readErr = rerr
		if dec, derr := zstd.NewReader(bytes.NewReader(raw)); derr == nil {
			tr := tar.NewReader(dec)
			for {
				if _, terr := tr.Next(); terr != nil {
					break
				}
				b, _ := io.ReadAll(tr)
				body = append(body, b...)
			}
			dec.Close()
		}
	}
	for _, e := range []error{perr, job.Error, readErr} {
		if e != nil {
			said += e.Error() + "\n"
		}
	}
	return string(body), said
}

// TestArchiverStage_AFileRenamedOverTheScannedOneIsNotArchived pins the #1711
// security review's first item. The contained open follows no link, but a
// rename isn't a link: a file, or a directory on the path, renamed over the
// one the scan found between the scan and the open was read, and archived
// under the scanned name. The scan records each file's identity (device and
// inode; volume and file ID on Windows), and a file opened as another is
// refused, as a changed one is.
func TestArchiverStage_AFileRenamedOverTheScannedOneIsNotArchived(t *testing.T) {
	for _, tc := range []struct {
		name string
		swap func(t *testing.T, src string)
	}{
		{"a file renamed over the scanned one", func(t *testing.T, src string) {
			secret := filepath.Join(src, "secret.key")
			require.NoError(t, os.WriteFile(secret, []byte(secretContent1711), 0o600))
			require.NoError(t, os.Rename(secret, filepath.Join(src, "pub", "x.txt")))
		}},
		{"a directory renamed over the scanned one's", func(t *testing.T, src string) {
			secret := filepath.Join(src, "secret")
			require.NoError(t, os.MkdirAll(secret, 0o750))
			require.NoError(t, os.WriteFile(filepath.Join(secret, "x.txt"), []byte(secretContent1711), 0o600))
			require.NoError(t, os.Rename(filepath.Join(src, "pub"), filepath.Join(src, "pub.old")))
			require.NoError(t, os.Rename(secret, filepath.Join(src, "pub")))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := t.TempDir()
			require.NoError(t, os.MkdirAll(filepath.Join(src, "pub"), 0o750))
			require.NoError(t, os.WriteFile(filepath.Join(src, "pub", "x.txt"), []byte("cargoship-test 1711 public\n"), 0o600))
			file := scannedFile1711(t, src, "pub/x.txt")

			tc.swap(t, src) // after the scan, before the archiver opens it

			archived, said := archive1711(t, src, file)
			assert.NotContains(t, archived, secretContent1711, "a file renamed over the scanned one must not be archived")
			// #1732 review round 5: it says the identity changed, and that a
			// network or FUSE file system can change it with no replacement.
			assert.Contains(t, said, "changed since the scan", "the swap must be reported")
			assert.Contains(t, said, "on a network or FUSE file system", "with what else changes an identity")
		})
	}

	t.Run("the scanned file, unchanged, is archived", func(t *testing.T) {
		src := t.TempDir()
		require.NoError(t, os.MkdirAll(filepath.Join(src, "pub"), 0o750))
		require.NoError(t, os.WriteFile(filepath.Join(src, "pub", "x.txt"), []byte("cargoship-test 1711 public\n"), 0o600))
		archived, said := archive1711(t, src, scannedFile1711(t, src, "pub/x.txt"))
		assert.Empty(t, said)
		assert.Equal(t, "cargoship-test 1711 public\n", archived)
	})
}

// TestArchiverStage_TheCompressionProbeOpensOnlyTheScannedFile pins the #1711
// security review's second item. Before the archive, the compression probe
// opened each file of an unknown kind by its path (noatime.Open), following
// links and reading up to 1 MiB of whatever the path named, and an open of a
// FIFO swapped in after the scan blocked until a writer came. It opens through
// the contained open now, which refuses the FIFO unopened.
func TestArchiverStage_TheCompressionProbeOpensOnlyTheScannedFile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no FIFOs on Windows")
	}
	src := t.TempDir()
	scanned := filepath.Join(src, "x.dat") // .dat: the probe reads it
	require.NoError(t, os.WriteFile(scanned, bytes.Repeat([]byte("cargoship-test 1711 probe\n"), 400), 0o600))
	file := scannedFile1711(t, src, "x.dat")

	require.NoError(t, os.Remove(scanned))
	require.NoError(t, mkfifo1711(scanned))

	done := make(chan string, 1)
	go func() {
		_, said := archive1711(t, src, file)
		done <- said
	}()
	select {
	case said := <-done:
		assert.Contains(t, said, "not a regular file", "the FIFO must be refused unopened")
	case <-time.After(5 * time.Second):
		// Let the blocked open go, so the test ends.
		if w, err := os.OpenFile(scanned, os.O_WRONLY, 0); err == nil {
			_ = w.Close()
		}
		<-done
		t.Fatal("the archiver blocked opening a FIFO swapped in for the scanned file")
	}
}
