package pipeline

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/klauspost/compress/zstd"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/chunking"
)

const excludedContent1711 = "cargoship-test 1711 EXCLUDED CONTENT"

// linkedDirTree1711 makes a source tree with dir/file.txt (what the scan
// found) and excluded/sub/file.txt (what it left out), then swaps dir for an
// in-tree link to excluded/sub, as a local user who can write the tree can
// between the scan and the open. It returns the source root and the scanned
// path. dir may be nested ("a/b"). The test is skipped where links can't be
// made (Windows without the privilege).
func linkedDirTree1711(t *testing.T, dir string) (src, scanned string) {
	t.Helper()
	src = t.TempDir()
	scanned = filepath.Join(src, filepath.FromSlash(dir), "file.txt")
	require.NoError(t, os.MkdirAll(filepath.Dir(scanned), 0o750))
	require.NoError(t, os.WriteFile(scanned, []byte("cargoship-test 1711 scanned\n"), 0o600))
	excluded := filepath.Join(src, "excluded", "sub")
	require.NoError(t, os.MkdirAll(excluded, 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(excluded, "file.txt"), []byte(excludedContent1711), 0o600))

	// A relative link, so it stays in the tree: os.Root refuses an absolute
	// one as an escape.
	swapped := filepath.Join(src, filepath.FromSlash(dir))
	target, err := filepath.Rel(filepath.Dir(swapped), excluded)
	require.NoError(t, err)
	require.NoError(t, os.RemoveAll(swapped))
	if err := os.Symlink(target, swapped); err != nil {
		t.Skipf("can't make a link here: %v", err)
	}
	return src, scanned
}

// TestOpenContainedSourceFile_RefusesALinkedDirectory pins #1711: os.Root
// refuses an escape from the root, but follows a link that stays in the tree,
// and only the last component was checked for one. A directory swapped for a
// link to an excluded one between the scan and the open had the excluded file
// read under the scanned name. A link in any component below the root is
// refused now.
func TestOpenContainedSourceFile_RefusesALinkedDirectory(t *testing.T) {
	for _, dir := range []string{"b", "a/b", "a/b/c"} {
		t.Run(dir, func(t *testing.T) {
			src, scanned := linkedDirTree1711(t, dir)
			f, err := openContainedSourceFile(context.Background(), src, scanned, "", nil)
			if err == nil {
				body, _ := io.ReadAll(f)
				_ = f.Close()
				t.Fatalf("opened %s through a linked directory and read %q", scanned, body)
			}
			assert.ErrorContains(t, err, "symlink")
			assert.ErrorContains(t, err, filepath.FromSlash(dir), "names the component that is a link")
		})
	}
}

// TestOpenContainedSourceFile_OpensNestedFiles: a file under real
// directories, and under a source root that is itself a link (the source the
// user named), still opens.
func TestOpenContainedSourceFile_OpensNestedFiles(t *testing.T) {
	src := t.TempDir()
	path := filepath.Join(src, "a", "b", "c", "file.txt")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o750))
	require.NoError(t, os.WriteFile(path, []byte("cargoship-test 1711 nested"), 0o600))
	f, err := openContainedSourceFile(context.Background(), src, path, "", nil)
	require.NoError(t, err)
	body, err := io.ReadAll(f)
	require.NoError(t, err)
	require.NoError(t, f.Close())
	assert.Equal(t, "cargoship-test 1711 nested", string(body))

	link := filepath.Join(t.TempDir(), "source-link")
	if err := os.Symlink(src, link); err != nil {
		t.Skipf("can't make a link here: %v", err)
	}
	f, err = openContainedSourceFile(context.Background(), link, filepath.Join(link, "a", "b", "c", "file.txt"), "", nil)
	require.NoError(t, err, "the source root itself may be a link")
	require.NoError(t, f.Close())

	_, err = openContainedSourceFile(context.Background(), src, filepath.Join(src, "a", "missing.txt"), "", nil)
	assert.True(t, errors.Is(err, os.ErrNotExist), "a file gone since the scan is not-exist: %v", err)
}

// TestArchiverStage_LinkedDirectoryIsNotArchived pins #1711 through the
// archiver: the chunk the scan built names dir/file.txt, the directory is
// swapped for a link to an excluded one before the archiver opens it, and
// the chunk must fail without the excluded file's content in it.
func TestArchiverStage_LinkedDirectoryIsNotArchived(t *testing.T) {
	src, scanned := linkedDirTree1711(t, "b")
	stage, err := NewArchiverStage(&ArchiverConfig{Workers: 1, CompressionType: "zstd", SourcePath: src},
		make(chan *Job, 1), make(chan *Job, 1))
	require.NoError(t, err)
	defer func() { _ = stage.Stop() }()

	job := &Job{ID: 0, Chunk: chunking.Chunk{ID: 0, TotalSize: 64, FileCount: 1, Files: []chunking.File{
		{Path: filepath.ToSlash(scanned), Size: 28, Directory: filepath.ToSlash(filepath.Dir(scanned))},
	}}}
	perr := stage.Process(context.Background(), job)

	var archived []byte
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
				body, _ := io.ReadAll(tr)
				archived = append(archived, body...)
			}
			dec.Close()
		}
	}
	assert.NotContains(t, string(archived), excludedContent1711, "the excluded file's content must not be archived")
	reported := []error{perr, job.Error, readErr}
	var said string
	for _, e := range reported {
		if e != nil {
			said += e.Error() + "\n"
		}
	}
	assert.True(t, strings.Contains(said, "symlink"), "the swap must be reported, got %q", said)
}
