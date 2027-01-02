//go:build integration

package cmd

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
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

// TestReaders_RefuseAManifestPlantedUnderAnotherSpellingOfTheRoot pins
// #2689 review round 5 as #3168 leaves it. A manifest planted under
// archives///dataset that names the root's data.bin with no checksum was
// read as a compacted version's merged file, and every reader wrote or
// printed it, and verify passed it. A manifest that records a prefix that
// isn't its canonical spelling is refused now, as the format floor refuses
// what a release before v0.58.0 wrote, so every reader refuses the plant
// before it reads a byte of the victim.
func TestReaders_RefuseAManifestPlantedUnderAnotherSpellingOfTheRoot(t *testing.T) {
	e := newUploadEmulator(t)
	pl := e.mergedPlant2689(t, "")
	gets := mergedGets2689(t, e.bucket, pl.victim, false)
	assertRefused2689(t, pl, readers2689(), func(string) []string {
		return []string{`prefix "archives///dataset" is not its canonical spelling "archives/dataset"`,
			"the manifest is refused (#3168)"}
	})
	assert.Zero(t, gets.Load(), "a reader read the victim")
}
