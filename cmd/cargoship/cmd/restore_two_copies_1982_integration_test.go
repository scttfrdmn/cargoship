//go:build integration

package cmd

import (
	"context"
	"os"
	"path"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestRestore_EachOfTwoCopiesOfOneFileByItsRecordedPath pins the way out the
// #1982 Upgrading note gives (review round 2, L3) for a version that holds
// one file under two spellings of a Windows root with different bytes, as a
// v0.51.1 dataset prune compacted a chain whose root changed case: nothing
// records which copy is newer, so a restore of the whole version refuses,
// and where the source is gone, each copy is restored by the path it
// records, into a destination of its own. Neither upload can run on POSIX,
// so the version is uploaded from a POSIX directory in direct mode, whose
// objects are read by key, and its manifest is rewritten as the compaction
// records it.
func TestRestore_EachOfTwoCopiesOfOneFileByItsRecordedPath(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	const prefix = "two-copies-1982"
	const older, newer = "cargoship-test 1982 A0, the older copy\n", "cargoship-test 1982 A, the newer\n"
	src := writeSourceTree(t, map[string]string{"u2/x.txt": older, "u3/x.txt": newer, "y.txt": "cargoship-test 1982 y\n"})
	out, err := e.upload(t, src, prefix)
	require.NoError(t, err, out)
	id := e.newUploadID(t, prefix)
	m, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, id)
	require.NoError(t, err)
	require.Empty(t, m.Chunks, "a direct-mode upload, whose objects aren't found by name")
	for i := range m.Files {
		switch rel := manifest.RelativeToSource(m.SourcePath, m.Files[i].Path); filepath.ToSlash(rel) {
		case "u2/x.txt":
			m.Files[i].Path = `C:\Data\x.txt`
		case "u3/x.txt":
			m.Files[i].Path = `c:\data\x.txt`
		default:
			m.Files[i].Path = `C:\Data\` + path.Base(filepath.ToSlash(rel))
		}
	}
	m.SourcePath = `C:\Data`
	require.NoError(t, m.UploadToS3(ctx, e.s3, true))
	url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + id

	out, err = runOut(t, NewRestoreCmd(), url, t.TempDir(), "--all", "--region", testRegion)
	require.Error(t, err, "the whole version doesn't restore one of the copies silently:\n%s", out)
	assert.Contains(t, err.Error()+out, "x.txt")

	for spelling, want := range map[string]string{`C:\Data\x.txt`: older, `c:\data\x.txt`: newer} {
		dest := t.TempDir()
		out, err := runOut(t, NewRestoreCmd(), url, dest, "--file", spelling, "--region", testRegion)
		require.NoError(t, err, "restore --file %s:\n%s", spelling, out)
		data, err := os.ReadFile(filepath.Join(dest, "x.txt"))
		require.NoError(t, err, "restore --file %s writes x.txt under its destination:\n%s", spelling, out)
		assert.Equal(t, want, string(data), "restore --file %s", spelling)
		_, err = os.Stat(filepath.Join(dest, "y.txt"))
		assert.ErrorIs(t, err, os.ErrNotExist, "restore --file %s writes that copy alone", spelling)
	}
}
