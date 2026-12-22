//go:build integration

package cmd

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/restore"
)

// mergedPlant2689 is a manifest planted under archives///dataset, which
// path.Join cleans to archives/dataset, as it cleans archives//dataset,
// where the v0.51.1 fixture's dataset is stored. It claims the fixture's
// root as its dataset's root and names the root's data.bin, the victim, at
// its key under archives/dataset. No listing of archives/dataset's trees
// finds the fixture's manifests, which are under archives//dataset, and
// there is no end of spellings that clean to it (#2689 review round 5, 1).
type mergedPlant2689 struct {
	url, victim string
	body        []byte // the victim's bytes
}

// mergedPlant2689 stores the fixture and a mergedPlant2689 whose entry of
// data.bin records the checksum sum, none for "".
func (e *uploadEmulator) mergedPlant2689(t *testing.T, sum string) mergedPlant2689 {
	t.Helper()
	_, ids := e.replayCleanedCompacted2689(t)
	pl := mergedPlant2689{victim: "archives/dataset/uploads/" + ids[0] + "/files/data.bin"}
	pl.body = e.object(t, pl.victim)
	const spelling = "archives///dataset"
	planted := fmt.Sprintf("20261223-%016x", time.Now().UnixNano())
	e.plantedSums2689(t, spelling, planted, ids[0], map[string]string{"data.bin": pl.victim},
		func(string) string { return sum })
	pl.url = "s3://" + e.bucket + "/" + spelling + "/uploads/" + planted
	return pl
}

// reader2689 is a command that reads a file of a version: read reads the
// plant's data.bin to dest and returns what it printed, and its error.
type reader2689 struct {
	name string
	read func(t *testing.T, pl mergedPlant2689, dest string) (string, error)
}

// readers2689 are restore, browse, download, restore jobs download, shell's
// get and cat, verify and verify --deep, and restore and download with
// --no-verify. shell reports a failed get or cat, and goes on: its error
// is the line that says so.
func readers2689() []reader2689 {
	run := func(newCmd func() *cobra.Command, toDest bool, args ...string) func(*testing.T, mergedPlant2689, string) (string, error) {
		return func(t *testing.T, pl mergedPlant2689, dest string) (string, error) {
			t.Helper()
			a := []string{pl.url}
			if toDest {
				a = append(a, dest)
			}
			return runOut(t, newCmd(), append(append(a, args...), "--region", testRegion)...)
		}
	}
	shell := func(line string) func(t *testing.T, pl mergedPlant2689, dest string) (string, error) {
		return func(t *testing.T, pl mergedPlant2689, dest string) (string, error) {
			t.Helper()
			verb, _, _ := strings.Cut(line, " ")
			out, err := runShellWith(t, strings.ReplaceAll(line, "DEST", shellArg(dest))+"\nexit\n", pl.url)
			for l := range strings.SplitSeq(out, "\n") {
				if err == nil && strings.Contains(l, verb+": ") {
					err = errors.New(l)
				}
			}
			return out, err
		}
	}
	return []reader2689{
		{name: "restore", read: run(NewRestoreCmd, true, "--all")},
		{name: "restore --no-verify", read: run(NewRestoreCmd, true, "--all", "--no-verify")},
		{name: "browse", read: run(func() *cobra.Command { return newBrowseCmd(selectAllFiles) }, true)},
		{name: "download", read: run(NewDownloadCmd, true)},
		{name: "download --no-verify", read: run(NewDownloadCmd, true, "--no-verify")},
		{name: "restore jobs download", read: jobDownload2689},
		{name: "shell get", read: shell("get data.bin DEST")},
		{name: "shell cat", read: shell("cat data.bin")},
		{name: "verify", read: run(NewVerifyCmd, false)},
		{name: "verify --deep", read: run(NewVerifyCmd, false, "--deep")},
	}
}

// jobDownload2689 runs restore jobs download of a ready job for the plant's
// data.bin, to dest.
func jobDownload2689(t *testing.T, pl mergedPlant2689, dest string) (string, error) {
	t.Helper()
	store, err := restore.NewDefaultStore()
	require.NoError(t, err)
	at, id, ok := strings.Cut(strings.TrimPrefix(pl.url, "s3://"), "/uploads/")
	require.True(t, ok)
	bucket, prefix, _ := strings.Cut(at, "/")
	job := &restore.Job{ID: fmt.Sprintf("%016x", time.Now().UnixNano()), Status: restore.JobStatusReady, S3URL: pl.url,
		OutputDir: dest, Prefix: prefix, UploadID: id, Region: testRegion, Bucket: bucket, Tier: "Standard",
		RestoreDays: 1, Selection: restore.SelectionCriteria{FilePaths: []string{"/src/data.bin"}}, CreatedAt: time.Now()}
	require.NoError(t, store.Save(job))
	return runOut(t, newRestoreJobsDownloadCmd(), job.ID)
}

// assertRefused2689 asserts that each of readers refuses the plant's
// data.bin: it fails, writes nothing to its destination, and prints none of
// the victim's bytes, and its output or error says what wants says.
func assertRefused2689(t *testing.T, pl mergedPlant2689, readers []reader2689, wants func(reader string) []string) {
	t.Helper()
	t.Setenv("XDG_DATA_HOME", t.TempDir()) // restore jobs' store
	for _, r := range readers {
		t.Run(r.name, func(t *testing.T) {
			dest := filepath.Join(t.TempDir(), "dest")
			require.NoError(t, os.Mkdir(dest, 0o700))
			out, err := r.read(t, pl, dest)
			require.Error(t, err, "%s read the victim:\n%s", r.name, out)
			entries, rerr := os.ReadDir(dest)
			require.NoError(t, rerr)
			assert.Empty(t, entries, "%s wrote to its destination", r.name)
			assert.NotContains(t, out, string(pl.body[:64]), "%s printed the victim's bytes", r.name)
			for _, want := range wants(r.name) {
				assert.Contains(t, out+err.Error(), want)
			}
		})
	}
}

// TestReaders_RefuseAMergedFileAPlantRecordsNoSHA256For pins #2689 review
// round 5. The binding read a compacted version's file of a merged upload
// where that upload stored it when no listing found a dataset at the prefix
// as path.Join cleans the version's, which can't find every one: the
// fixture's, at archives//dataset, isn't under archives/dataset. So a
// manifest planted under archives///dataset that names the root's data.bin
// with no checksum read it, and every reader wrote or printed it, and
// verify passed it. What binds such a file is the SHA-256 its entry records
// now: with none, it is read under archives///dataset, as every other key
// of the plant, where nothing is stored.
func TestReaders_RefuseAMergedFileAPlantRecordsNoSHA256For(t *testing.T) {
	e := newUploadEmulator(t)
	pl := e.mergedPlant2689(t, "")
	assertRefused2689(t, pl, readers2689(), func(string) []string { return []string{"archives///dataset/" + pl.victim} })
}

// TestReaders_CheckAMergedFilesSHA256WithVerificationOff pins #2689 review
// round 5 for a plant that records a checksum, which isn't the victim's: a
// planter who can't read it can't record its SHA-256, which no ETag gives.
// Every reader checks the file against it, restore and download with
// --no-verify too, which wrote it, and verify --deep. restore keeps it in a
// temporary file until it is checked, so a mismatch leaves nothing at the
// destination. verify without --deep reads no data (#2689 review round 6):
// it passes the plant, reads nothing of the victim, and says that the
// file is checked when it is read, and by --deep.
func TestReaders_CheckAMergedFilesSHA256WithVerificationOff(t *testing.T) {
	e := newUploadEmulator(t)
	pl := e.mergedPlant2689(t, strings.Repeat("0", 64))
	readers := slices.DeleteFunc(readers2689(), func(r reader2689) bool { return r.name == "verify" })
	assertRefused2689(t, pl, readers, func(reader string) []string {
		if reader == "verify --deep" {
			return []string{"stored bytes do not match the per-file checksum"}
		}
		return []string{"checksum mismatch for /src/data.bin: s3://" + e.bucket + "/" + pl.victim}
	})

	t.Run("verify", func(t *testing.T) {
		gets := mergedGets2689(t, e.bucket, pl.victim, false)
		out, err := runOut(t, NewVerifyCmd(), pl.url, "--region", testRegion)
		require.NoError(t, err, out)
		assert.Contains(t, out, "Merged files: 1 file a prune before v0.52.0 merged into this dataset")
		assert.Zero(t, gets.Load(), "verify read the victim")
	})
}

// TestReaders_ReadTheMergedFilesOfTheV0511Fixtures pins that the real
// v0.51.1 fixtures, whose entries record each file's SHA-256, still read:
// the head of each restores every file with --no-verify, each with its own
// bytes, and verify and verify --deep pass it. verify without --deep says
// how many files the prune merged into the dataset, which only their
// SHA-256 binds to it, and reads none (#2689 review round 6).
func TestReaders_ReadTheMergedFilesOfTheV0511Fixtures(t *testing.T) {
	for _, tc := range []struct {
		dir    string
		merged int
	}{{cleanedCompacted2689, 1}, {cleanedCompactedHead2689, 2}} {
		t.Run(filepath.Base(tc.dir), func(t *testing.T) {
			e := newUploadEmulator(t)
			prefix, ids := e.replayCleanedFixture2689(t, tc.dir)
			url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + ids[2]
			out, err := runOut(t, NewVerifyCmd(), url, "--region", testRegion)
			require.NoError(t, err, out)
			assert.Contains(t, out, mergedFilesNote(tc.merged))
			out, err = runOut(t, NewVerifyCmd(), url, "--deep", "--region", testRegion)
			require.NoError(t, err, out)

			want := restoredTree(t, e, prefix, ids[2])
			dest := t.TempDir()
			out, err = runOut(t, NewRestoreCmd(), url, dest, "--all", "--no-verify", "--region", testRegion)
			require.NoError(t, err, out)
			assert.Equal(t, want, snapshotTree(t, dest))
			assert.Len(t, want["data.bin"], 4096, "the root's file")
		})
	}
}
