package pipeline

import (
	"errors"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/sourcefs"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// swaps2273 are the swaps #2273's review tests make, below base: a
// directory above the root, and the root itself, each for a link to its
// counterpart in the other tree.
var swaps2273 = []struct {
	name      string
	rel, link string
}{
	{"a directory above the root", "share", "other"},
	{"the root itself", filepath.Join("share", "docs"), filepath.Join("other", "docs")},
}

// swapTrees2273 makes base/share/docs, the root, holding mine, and
// base/other/docs holding theirs, each a set of slash-separated paths of
// files, and returns base and the root. It skips a test where no symbolic
// link can be made.
func swapTrees2273(t *testing.T, mine, theirs []string) (base, docs string) {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	if err := os.Symlink(base, filepath.Join(base, "probe")); err != nil {
		t.Skipf("can't make a symbolic link here: %v", err)
	}
	require.NoError(t, os.Remove(filepath.Join(base, "probe")))
	for dir, rels := range map[string][]string{"share/docs": mine, "other/docs": theirs} {
		require.NoError(t, os.MkdirAll(filepath.Join(base, filepath.FromSlash(dir)), 0o750))
		for _, rel := range rels {
			p := filepath.Join(base, filepath.FromSlash(dir+"/"+rel))
			require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o750))
			require.NoError(t, os.WriteFile(p, []byte("cargoship-test 2273: "+dir+"\n"), 0o600))
		}
	}
	return base, filepath.Join(base, "share", "docs")
}

// swap2273 renames base/rel away and puts a link to base/link in its place,
// undone when the test ends. It skips the test where Windows refuses to
// rename a directory a handle is open in.
func swap2273(t *testing.T, base, rel, link string) {
	t.Helper()
	swapped := filepath.Join(base, rel)
	if err := os.Rename(swapped, swapped+".old"); err != nil {
		if runtime.GOOS != "windows" || !errors.Is(err, fs.ErrPermission) {
			t.Fatalf("rename %s away: %v", swapped, err)
		}
		t.Skipf("Windows refused to rename %s, which a handle is open in: %v", swapped, err)
	}
	t.Cleanup(func() {
		assert.NoError(t, os.Remove(swapped))
		assert.NoError(t, os.Rename(swapped+".old", swapped))
	})
	require.NoError(t, os.Symlink(filepath.Join(base, link), swapped))
}

// heldMounts2273 is a run's mounts, holding the root at path, open (as
// Pipeline.Run holds it), closed when the test ends.
func heldMounts2273(t *testing.T, path string) *smbMounts {
	t.Helper()
	root := sourcefs.Open(path)
	t.Cleanup(func() { assert.NoError(t, root.Close()) })
	require.True(t, root.Held())
	m := newSMBMounts()
	m.root = root
	return m
}

// walked is the paths a walk of root through m (walkSource) visits,
// relative to root and slash-separated, and the error it returned.
func walked(m *smbMounts, root string) ([]string, error) {
	var got []string
	err := walkSource(m, root, func(path string, _ os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		got = append(got, filepath.ToSlash(rel))
		return nil
	})
	return got, err
}

// TestWalkSource_ListsTheRootItHolds is #2273's review, nit 1: the scan's
// walk (walkSource) lists the tree the run holds, and none of the tree a
// link swapped in on its path names, whose names differ from its own in
// each directory. A walk by path lists the other tree's.
func TestWalkSource_ListsTheRootItHolds(t *testing.T) {
	for _, tc := range swaps2273 {
		t.Run(tc.name, func(t *testing.T) {
			base, docs := swapTrees2273(t, []string{"mine.txt", "sub/only-mine.txt"},
				[]string{"theirs.txt", "sub/only-theirs.txt"})
			m := heldMounts2273(t, docs)
			swap2273(t, base, tc.rel, tc.link)

			got, err := walked(m, docs)
			require.NoError(t, err)
			assert.Equal(t, []string{".", "mine.txt", "sub", "sub/only-mine.txt"}, got,
				"the walk lists the root the run holds")
			names, err := os.ReadDir(docs)
			require.NoError(t, err)
			var byPath []string
			for _, e := range names {
				byPath = append(byPath, e.Name())
			}
			assert.Equal(t, []string{"sub", "theirs.txt"}, byPath, "where the path names the other tree")
		})
	}
}

// TestRunRoot_RefusesAnyOtherPath is #2273's review, nit 2: a run that
// holds its root reads nothing of its source by path, so a walk or an open
// of a root spelled otherwise, or of another directory, is refused, where it
// fell back to a read by path. A run that holds no root reads by path, as
// does a stage built outside a run.
func TestRunRoot_RefusesAnyOtherPath(t *testing.T) {
	_, docs := swapTrees2273(t, []string{"mine.txt"}, []string{"theirs.txt"})
	other := filepath.Join(filepath.Dir(filepath.Dir(docs)), "other", "docs")
	m := heldMounts2273(t, docs)
	sep := string(filepath.Separator)
	for _, path := range []string{docs + sep, docs + sep + ".", other} {
		t.Run(path, func(t *testing.T) {
			got, err := walked(m, path)
			require.Error(t, err, "a walk of %s", path)
			assert.Empty(t, got)
			assert.Contains(t, err.Error(), "refusing to read "+path+" by its path")
			if filepath.Clean(path) == filepath.Clean(docs) {
				return // one directory: its reads below are of the root
			}
			_, err = openRunRoot(path, m)
			require.Error(t, err, "an open of %s", path)
			assert.Contains(t, err.Error(), "refusing to read "+path+" by its path")
		})
	}
	t.Run("the root, spelled as the run holds it", func(t *testing.T) {
		got, err := walked(m, docs)
		require.NoError(t, err)
		assert.Equal(t, []string{".", "mine.txt"}, got)
	})
	t.Run("no root held", func(t *testing.T) {
		for _, m := range []*smbMounts{nil, newSMBMounts()} {
			got, err := walked(m, other)
			require.NoError(t, err)
			assert.Equal(t, []string{".", "theirs.txt"}, got)
		}
	})
}

// TestNewPipeline_ProbesCaseThroughTheRootItHolds is #2273's review, I2:
// how the source compares names (#2297), which the version records and a
// merge of the chain and verify fold names by, is probed through the root
// the run is given (PipelineConfig.SourceRoot). The probe read the path,
// after the cycle's last check of it, so a link swapped in on it had the
// version record the other tree's answer. The root holds no name with a
// letter, so the probe can't tell; the other tree's can.
func TestNewPipeline_ProbesCaseThroughTheRootItHolds(t *testing.T) {
	for _, tc := range swaps2273 {
		t.Run(tc.name, func(t *testing.T) {
			base, docs := swapTrees2273(t, []string{"123.456"}, []string{"letters.txt"})
			m := heldMounts2273(t, docs)
			swap2273(t, base, tc.rel, tc.link)
			require.NotNil(t, manifest.ProbeSourceFoldsCase(docs), "a probe by path reads the other tree")

			client := s3.New(s3.Options{Region: "us-east-1", BaseEndpoint: aws.String("http://s3.cargoship-test.invalid"),
				Credentials: credentials.NewStaticCredentialsProvider("test", "test", ""), UsePathStyle: true,
				HTTPClient: &http.Client{Transport: refuseAll{}}, RetryMaxAttempts: 1})
			p, err := NewPipeline(&PipelineConfig{ScannerWorkers: 1, ArchiverWorkers: 1, UploaderWorkers: 1,
				S3Bucket: "b", S3Client: client, UseRealS3: true, EnableManifest: true, UploadID: "u",
				SourcePath: docs, SourceRoot: m.root})
			require.NoError(t, err)
			t.Cleanup(func() { _ = p.Close() }) // #3137: the upload's lock, as the pipeline isn't run
			mb, ok := p.manifestBuilder.(*manifest.Builder)
			require.True(t, ok)
			assert.Nil(t, mb.Build().SourceFoldsCase, "the probe reads the root the run holds, whose names tell nothing")
		})
	}
}

// refuseAll is a transport that sends nothing: a test's S3 client may make
// no request.
type refuseAll struct{}

func (refuseAll) RoundTrip(r *http.Request) (*http.Response, error) {
	return nil, errors.New("cargoship-test 2273: no request may be sent: " + r.Method + " " + r.URL.Path)
}

// TestRecheckOriginals_StatsBelowTheRootItHolds is #2273's review: the
// check after the upload that an original stored without a checksum is
// still as it was hashed (recheckOriginals, #2309 review) opens it below the
// root the run holds, on the run's mounts. It was given none, so it opened
// the original by its path: with a link swapped in above the root, it read
// the other tree's file, of another size, and took the duplicates for ones
// no object holds the bytes of.
func TestRecheckOriginals_StatsBelowTheRootItHolds(t *testing.T) {
	base, docs := swapTrees2273(t, []string{"orig.bin", "dup.bin"}, nil)
	theirs := filepath.Join(base, "other", "docs", "orig.bin")
	require.NoError(t, os.WriteFile(theirs, []byte("cargoship-test 2273: the other tree's, of another size\n"), 0o600))
	orig, dup := filepath.Join(docs, "orig.bin"), filepath.Join(docs, "dup.bin")
	info, err := os.Stat(orig)
	require.NoError(t, err)

	idx := manifest.NewFileDeduplicationIndex()
	idx.SetChangeTime(statusChangeTime) // as the pipeline's index records it
	_, _, err = idx.AddFile(orig, -1, -1, "")
	require.NoError(t, err)
	isDup, loc, err := idx.AddFile(dup, -1, -1, "")
	require.NoError(t, err)
	require.True(t, isDup)
	b, err := manifest.NewBuilder("u1", docs, "b", "p", "us-east-1")
	require.NoError(t, err)
	b.AddFile(manifest.FileEntry{Path: orig, Size: info.Size(), ModTime: info.ModTime(),
		S3Key: "p/uploads/u1/files/orig.bin", ObjectETag: "e", Mode: new(uint32(0o644))}) // stored without a checksum
	b.AddFile(manifest.FileEntry{Path: dup, Size: info.Size(), IsDuplicate: true, DuplicateOfHash: loc.Hash,
		Checksum: loc.Hash, ChunkID: -1, ShardID: -1, Mode: new(uint32(0o644))})
	require.Len(t, b.UncheckedOriginals(idx), 1)

	m := heldMounts2273(t, docs)
	swap2273(t, base, "share", "other")
	p := &Pipeline{config: &PipelineConfig{SourcePath: docs}, scanner: &ScannerStage{config: &ScannerConfig{mounts: m}}}
	p.recheckOriginals(b, idx)
	assert.Empty(t, b.UnheldDuplicates(idx), "the original the run holds is as it was hashed")
}

// TestHoldSourceRoot_RefusesARootItDoesntHold pins #2273's review, round 2,
// nit 4: a caller's root that isn't a directory held open (Root.Held) was
// taken, and the run, holding none, read its source by its path. No cycle
// passes one, since its checks refuse it first; the refusal is the run's
// own now, so the guarantee doesn't rest on the order of the caller's steps.
func TestHoldSourceRoot_RefusesARootItDoesntHold(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "f")
	require.NoError(t, os.WriteFile(file, []byte("cargoship-test 2273\n"), 0o600))
	for name, path := range map[string]string{
		"a file":                  file,
		"a path that isn't there": filepath.Join(dir, "gone"),
	} {
		t.Run(name, func(t *testing.T) {
			root := sourcefs.Open(path)
			require.False(t, root.Held())
			p := &Pipeline{config: &PipelineConfig{SourcePath: path, SourceRoot: root}}
			got, _, err := p.holdSourceRoot(path)
			require.Error(t, err, "the run would read %s by its path", path)
			assert.Nil(t, got)
			assert.Contains(t, err.Error(), "isn't a directory held open")
		})
	}
	t.Run("a directory held open", func(t *testing.T) {
		root := sourcefs.Open(dir)
		t.Cleanup(func() { assert.NoError(t, root.Close()) })
		p := &Pipeline{config: &PipelineConfig{SourcePath: dir, SourceRoot: root}}
		got, release, err := p.holdSourceRoot(dir)
		require.NoError(t, err)
		release()
		assert.Same(t, root, got)
		assert.True(t, root.Held(), "the caller's root, which the run doesn't close")
	})
}
