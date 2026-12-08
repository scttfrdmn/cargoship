//go:build integration

package cmd

import (
	"context"
	"path"
	"path/filepath"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// copiesBesideAnother1972 uploads a version that holds x.txt under two
// spellings of a Windows root, `C:\Data\x.txt` (older) and `c:\data\x.txt`
// (newer), beside another file, `C:\Data\X.txt`, which a destination that
// ignores case makes the same path, as twoCopies1972 builds one. The other
// file is recorded first when otherFirst, or else last. It returns the
// version's URL.
func copiesBesideAnother1972(t *testing.T, e *uploadEmulator, prefix, older, newer, other string, otherFirst bool) string {
	t.Helper()
	ctx := context.Background()
	src := writeSourceTree(t, map[string]string{"u1/X.txt": other, "u2/x.txt": older, "u3/x.txt": newer})
	out, err := e.upload(t, src, prefix)
	require.NoError(t, err, out)
	id := e.newUploadID(t, prefix)
	m, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, id)
	require.NoError(t, err)
	require.Empty(t, m.Chunks, "a direct-mode upload, whose objects aren't found by name")
	for i := range m.Files {
		switch rel := filepath.ToSlash(manifest.RelativeToSource(m.SourcePath, m.Files[i].Path)); path.Dir(rel) {
		case "u1":
			m.Files[i].Path = `C:\Data\X.txt`
		case "u2":
			m.Files[i].Path = `C:\Data\x.txt`
		case "u3":
			m.Files[i].Path = `c:\data\x.txt`
		}
	}
	slices.SortStableFunc(m.Files, func(a, b manifest.FileEntry) int {
		isOther := func(f manifest.FileEntry) int {
			if f.Path == `C:\Data\X.txt` {
				return 1
			}
			return 0
		}
		if otherFirst {
			return isOther(b) - isOther(a)
		}
		return isOther(a) - isOther(b)
	})
	m.SourcePath = `C:\Data`
	require.NoError(t, m.UploadToS3(ctx, e.s3, true))
	return "s3://" + e.bucket + "/" + prefix + "/uploads/" + id
}

// TestRestore_ACollisionBesideTwoCopiesIsRefusedForItAlone pins #2017 review
// round 3's L-1. A version held x.txt under two spellings of its root beside
// X.txt, another file, and --keep-copy named one of x.txt's copies. On a
// destination that ignores case, the restore compared each file only with
// the first to claim its path there. With X.txt first, it found no copies
// of x.txt, so it refused the restore twice: once because --keep-copy named
// no copy, which was false, and once for the collision, as a usage error
// (exit 2). With X.txt last, it refused for the collision alone (exit 1).
// It now refuses for the collision alone in either order, as a failed
// restore (exit 1), and writes nothing. On a destination that tells X.txt
// from x.txt, the restore writes both, x.txt from the copy --keep-copy
// names.
func TestRestore_ACollisionBesideTwoCopiesIsRefusedForItAlone(t *testing.T) {
	e := newUploadEmulator(t)
	const older, newer, other = "cargoship-test 2017 x.txt, the older copy\n", "cargoship-test 2017 x.txt, the newer\n",
		"cargoship-test 2017 X.txt, another file\n"
	folds := caseFolded(t, t.TempDir())
	for _, otherFirst := range []bool{true, false} {
		name := map[bool]string{true: "X.txt first", false: "X.txt last"}[otherFirst]
		t.Run(name, func(t *testing.T) {
			prefix := map[bool]string{true: "l1-first", false: "l1-last"}[otherFirst]
			url := copiesBesideAnother1972(t, e, prefix, older, newer, other, otherFirst)
			dest := t.TempDir()
			out, err := runOut(t, NewRestoreCmd(), url, dest, "--all", "--keep-copy", "c:/data/x.txt", "--region", testRegion)
			if !folds {
				require.NoError(t, err, out)
				assert.Equal(t, other, readOr(t, dest, "X.txt"))
				assert.Equal(t, newer, readOr(t, dest, "x.txt"), "the copy --keep-copy names")
				assert.Contains(t, out, `C:\Data\x.txt: left out for c:\data\x.txt, which --keep-copy names`)
				return
			}
			require.Error(t, err, "X.txt and x.txt are one path here:\n%s", out)
			t.Log(err)
			assert.Equal(t, ExitError, ExitCode(err), "a failed restore, not a usage error: %v", err)
			assert.ErrorContains(t, err, "1 output path collision(s)")
			assert.ErrorContains(t, err, "the destination filesystem ignores case")
			assert.NotContains(t, err.Error(), "names no copy", "--keep-copy names one of x.txt's copies")
			assert.NotErrorIs(t, err, manifest.ErrKeepCopy)
			nothingIn1972(t, dest, "a refused restore writes nothing")
		})
	}
}
