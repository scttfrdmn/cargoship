//go:build integration

package cmd

import (
	"context"
	"os"
	"path"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/restore"
)

// twoCopies1972 uploads a version that holds x.txt under two spellings of a
// Windows root, as a v0.51.1 dataset prune compacted a chain whose root
// changed case: older under `C:\Data` and newer under `c:\data`, with y.txt
// once. Neither upload can run on POSIX, so the version is uploaded from a
// POSIX directory in direct mode, whose objects are read by key, and its
// manifest is rewritten as the compaction records it. It returns the
// version's URL, its prefix and its upload ID.
func twoCopies1972(t *testing.T, e *uploadEmulator, prefix, older, newer string) (url, id string) {
	t.Helper()
	ctx := context.Background()
	src := writeSourceTree(t, map[string]string{"u2/x.txt": older, "u3/x.txt": newer, "y.txt": "cargoship-test 1972 y\n"})
	out, err := e.upload(t, src, prefix)
	require.NoError(t, err, out)
	id = e.newUploadID(t, prefix)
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
	return "s3://" + e.bucket + "/" + prefix + "/uploads/" + id, id
}

// readOr returns the content of rel under dest, or "" if there is none.
func readOr(t *testing.T, dest, rel string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dest, rel))
	if err != nil {
		require.ErrorIs(t, err, os.ErrNotExist)
		return ""
	}
	return string(data)
}

// nothingIn1972 asserts that dir holds nothing.
func nothingIn1972(t *testing.T, dir, msg string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	assert.Empty(t, entries, msg)
}

// TestRestore_KeepCopyChoosesOfTwoCopies pins #1972 on the emulator for a
// version that holds x.txt under two spellings of its root with different
// bytes. Its restore was refused as two files restoring to x.txt, with a
// hint ("separate directories or without --flatten") that doesn't help, and
// no flag chose a copy. The refusal now names each copy with its size and
// modification time and the way to choose, and --keep-copy writes the copy
// it names, with the version's other files, and says which it left out. A
// --keep-copy that names no copy refuses the restore. download takes the
// flag too.
func TestRestore_KeepCopyChoosesOfTwoCopies(t *testing.T) {
	e := newUploadEmulator(t)
	const older, newer = "cargoship-test 1972 A0, the older copy\n", "cargoship-test 1972 A, the newer\n"
	url, _ := twoCopies1972(t, e, "keep-copy-1972", older, newer)

	dest := t.TempDir()
	out, err := runOut(t, NewRestoreCmd(), url, dest, "--all", "--region", testRegion)
	require.Error(t, err, "neither copy is restored in place of the other:\n%s", out)
	t.Log(err)
	for _, want := range []string{`"C:\\Data\\x.txt" (39 bytes, modified `, `"c:\\data\\x.txt" (33 bytes, modified `, "--keep-copy PATH", "--file PATH"} {
		assert.ErrorContains(t, err, want)
	}
	nothingIn1972(t, dest, "a refused restore writes nothing")

	for spelling, want := range map[string]string{`c:\data\x.txt`: newer, `C:\Data\x.txt`: older, "c:/data/x.txt": newer} {
		dest := t.TempDir()
		out, err := runOut(t, NewRestoreCmd(), url, dest, "--all", "--keep-copy", spelling, "--region", testRegion)
		require.NoError(t, err, "--keep-copy %s:\n%s", spelling, out)
		assert.Equal(t, want, readOr(t, dest, "x.txt"), "--keep-copy %s: that copy", spelling)
		assert.Equal(t, "cargoship-test 1972 y\n", readOr(t, dest, "y.txt"), "--keep-copy %s: and the version's other files", spelling)
		assert.Contains(t, out, "Left out 1 copy(ies) of files a version records under two spellings of its source root")
		assert.Contains(t, out, ": left out for ", "--keep-copy %s: the copy left out is named", spelling)
	}

	dest = t.TempDir()
	out, err = runOut(t, NewRestoreCmd(), url, dest, "--all", "--json", "--keep-copy", `c:\data\x.txt`, "--region", testRegion)
	require.NoError(t, err, out)
	assert.Contains(t, out, `"copies_left_out":1`)

	dest = t.TempDir()
	out, err = runOut(t, NewRestoreCmd(), url, dest, "--all", "--keep-copy", `C:\Data\nope.txt`, "--region", testRegion)
	require.Error(t, err, "a --keep-copy that names no copy isn't ignored:\n%s", out)
	assert.ErrorContains(t, err, `--keep-copy "C:\\Data\\nope.txt" names no copy`)
	nothingIn1972(t, dest, "a refused restore writes nothing")

	dest = t.TempDir()
	out, err = runOut(t, NewDownloadCmd(), url, dest, "--region", testRegion)
	require.Error(t, err, "download refuses as restore does:\n%s", out)
	assert.ErrorContains(t, err, "--keep-copy PATH")
	out, err = runOut(t, NewDownloadCmd(), url, dest, "--keep-copy", `c:\data\x.txt`, "--region", testRegion)
	require.NoError(t, err, out)
	assert.Equal(t, newer, readOr(t, dest, "x.txt"))
	assert.Contains(t, out, `C:\Data\x.txt: left out for c:\data\x.txt, which --keep-copy names`)

	dest = t.TempDir()
	out, err = runOut(t, newBrowseCmd(selectAllFiles), url, dest, "--region", testRegion)
	require.Error(t, err, "browse refuses as restore does:\n%s", out)
	assert.ErrorContains(t, err, "--keep-copy PATH")
	out, err = runOut(t, newBrowseCmd(selectAllFiles), url, dest, "--keep-copy", `C:\Data\x.txt`, "--region", testRegion)
	require.NoError(t, err, out)
	assert.Equal(t, older, readOr(t, dest, "x.txt"))
	assert.Contains(t, out, `c:\data\x.txt: left out for C:\Data\x.txt, which --keep-copy names`)
}

// TestRestore_TwoCopiesOfOneFilesBytesRestoreOnce pins #1972 on the emulator
// for a version that holds x.txt under two spellings of its root with the
// same bytes: they are one file, and the restore writes it once, where it
// was refused as two files. It is #1993 review round 2's M-A: `dataset prune
// --keep-last 1` of a chain whose root changed case leaves such a version
// with no parent, and a restore of it never reaches MergeChain.
func TestRestore_TwoCopiesOfOneFilesBytesRestoreOnce(t *testing.T) {
	e := newUploadEmulator(t)
	const body = "cargoship-test 1972 one file's bytes\n"
	url, _ := twoCopies1972(t, e, "same-copies-1972", body, body)
	dest := t.TempDir()
	out, err := runOut(t, NewRestoreCmd(), url, dest, "--all", "--region", testRegion)
	require.NoError(t, err, out)
	assert.Equal(t, body, readOr(t, dest, "x.txt"))
	assert.Equal(t, "cargoship-test 1972 y\n", readOr(t, dest, "y.txt"))
	assert.Contains(t, out, `c:\data\x.txt: left out for C:\Data\x.txt, which holds the same bytes`)
}

// TestRestoreJobsDownload_KeepCopy pins #1972 for a restore that waits on a
// Glacier retrieval: restore --keep-copy saves the choice with its job, and
// the job's download writes that copy. A job saved without one is refused,
// stays ready, and is downloaded by a run that passes --keep-copy. Since
// #2017 review round 2 a restore without one is refused before it requests a
// retrieval (TestKeepCopy_IsCheckedBeforeAGlacierRequestOrADryRun), so such a
// job is one a v0.51.1 restore saved, and the test saves it so.
func TestRestoreJobsDownload_KeepCopy(t *testing.T) {
	const older, newer = "cargoship-test 1972 A0, the older copy\n", "cargoship-test 1972 A, the newer\n"
	for _, saved := range []bool{true, false} {
		name := "the restore's --keep-copy is saved with its job"
		if !saved {
			name = "a job saved without one"
		}
		t.Run(name, func(t *testing.T) {
			e := newUploadEmulator(t)
			t.Setenv("XDG_DATA_HOME", t.TempDir()) // the job store, this test's alone
			prefix := "keep-copy-job-1972"
			if !saved {
				prefix += "-none"
			}
			url, id := twoCopies1972(t, e, prefix, older, newer)
			var objects []string
			for _, k := range e.keys(t, prefix) {
				if strings.HasPrefix(k, prefix+"/uploads/"+id+"/") && !strings.Contains(path.Base(k), "manifest") {
					objects = append(objects, k)
				}
			}
			require.NotEmpty(t, objects)
			thaw := e.freeze(t, objects...)
			proxy := newGlacierProxy(t)
			t.Setenv("AWS_ENDPOINT_URL", proxy.url)

			dest := t.TempDir()
			out, err := runOut(t, NewRestoreCmd(), url, dest, "--region", testRegion, "--all", "--keep-copy", `c:\data\x.txt`)
			require.Error(t, err, out)
			require.Equal(t, ExitPending, ExitCode(err), "%v\n%s", err, out)

			thaw()
			store, job := onlyJob(t)
			require.Equal(t, []string{`c:\data\x.txt`}, job.KeepCopies)
			job.Status = restore.JobStatusReady
			if !saved {
				job.KeepCopies = nil // as v0.51.1 saved it
			}
			require.NoError(t, store.Save(job))
			out, err = runOut(t, newRestoreJobsDownloadCmd(), job.ID)
			if !saved {
				require.Error(t, err, "the job's download doesn't choose a copy:\n%s", out)
				assert.ErrorContains(t, err, "--keep-copy PATH")
				_, job = onlyJob(t)
				assert.Equal(t, restore.JobStatusReady, job.Status, "a refused download leaves the job ready for a run with the flag: %s", job.Error)
				nothingIn1972(t, dest, "a refused download writes nothing")
				out, err = runOut(t, newRestoreJobsDownloadCmd(), job.ID, "--keep-copy", `c:\data\nope.txt`)
				require.Error(t, err, "a --keep-copy that names no copy:\n%s", out)
				assert.Equal(t, ExitUsage, ExitCode(err), "a usage error")
				_, job = onlyJob(t)
				assert.Equal(t, restore.JobStatusReady, job.Status, "so does a --keep-copy that names no copy: %s", job.Error)
				out, err = runOut(t, newRestoreJobsDownloadCmd(), job.ID, "--keep-copy", `c:\data\x.txt`)
			}
			require.NoError(t, err, "the download writes the copy --keep-copy names:\n%s", out)
			assert.Contains(t, out, `C:\Data\x.txt: left out for c:\data\x.txt, which --keep-copy names`)
			_, job = onlyJob(t)
			assert.Equal(t, restore.JobStatusComplete, job.Status)
			assert.Equal(t, newer, readOr(t, dest, "x.txt"))
			assert.Equal(t, "cargoship-test 1972 y\n", readOr(t, dest, "y.txt"))
		})
	}
}
