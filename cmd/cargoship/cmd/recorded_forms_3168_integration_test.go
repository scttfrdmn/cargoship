//go:build integration

package cmd

import (
	"path/filepath"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/floor"
	"github.com/scttfrdmn/cargoship/internal/floor/floortest"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
)

// #3168 removed the forms a release before v0.58.0 recorded in a manifest,
// and no release since writes: a prefix that isn't its canonical spelling,
// an upload ID that isn't one (DF-12), and chunk and direct file keys of
// the layouts before (a URL, the bucket, a leading slash; a direct file at
// the prefix's root, in its upload's root, or under the prefix as path.Join
// cleaned it). FromJSON refuses such a manifest as the format floor refuses
// what such a release wrote (D1). And a destroyer that would act on an
// upload root that holds no manifest looks first under the other spellings
// of its prefix, where such a release may have stored the manifest that
// names those objects (D2).

// recordedFormID3168 is the upload whose manifest records a removed form.
const recordedFormID3168 = "20261202-3168b1c2d3e4f5a6"

// plantRecordedForm3168 stores, at the canonical key of recordedFormID3168
// under prefix, a manifest marked with the format floor that builds on
// previous in dataset ds and records its previous_manifest_id as "A/B",
// which reads as upload A's manifest key (DF-12), and returns its key.
func plantRecordedForm3168(t *testing.T, e *uploadEmulator, prefix, ds, previous string) string {
	t.Helper()
	m := &manifest.Manifest{Version: manifest.ManifestVersion, UploadID: recordedFormID3168, Bucket: e.bucket,
		Prefix: prefix, SourcePath: "/src", DatasetID: ds, VersionOrdinal: 3, PreviousManifestID: "A/B",
		SyncType: manifest.SyncTypeIncremental, Files: []manifest.FileEntry{{Path: "/src/z.txt",
			S3Key: manifest.UploadKey(prefix, recordedFormID3168, "files/z.txt"), Size: 1}}}
	if previous == "" {
		m.SyncType, m.VersionOrdinal = manifest.SyncTypeFull, 1
	}
	data, err := m.ToJSON()
	require.NoError(t, err)
	key := manifest.UploadKey(prefix, recordedFormID3168, manifest.ManifestFileName)
	e.putObject(t, key, string(data))
	return key
}

// TestPassOver_WarnsOfAManifestThatRecordsARemovedForm pins #3168 D1 (a): a
// manifest that records a form no release since v0.58.0 writes is refused as
// the floor refuses what such a release wrote, so each command treats it as
// any manifest it can't read. Those that pass over a prefix's manifests,
// dataset versions and diff, and a restore of a named version of a dataset,
// warn of it, read nothing of it, and go on. Those that need every version,
// as it could be the dataset's newest (dataset list, a restore of the
// latest version, prune, sync), refuse, naming it. A read of it by its URL
// refuses, as the floor refuses.
func TestPassOver_WarnsOfAManifestThatRecordsARemovedForm(t *testing.T) {
	const prefix = "p3168p"
	e := newUploadEmulator(t)
	ds, ids := syncTwice3167(t, e, prefix)
	plantRecordedForm3168(t, e, prefix, ds, ids[1])
	const fact = `previous_manifest_id "A/B" is not an upload ID`
	at := "s3://" + e.bucket + "/" + prefix
	type run struct {
		name string
		cmd  *cobra.Command
		args []string
	}
	for _, run := range []run{
		{"dataset versions", NewDatasetCmd(), []string{"versions", at, "--dataset-id", ds}},
		{"dataset diff", NewDatasetCmd(), []string{"diff", at, "--dataset-id", ds, "--from", ids[0], "--to", ids[1]}},
		{"restore --dataset-id --version", NewRestoreCmd(), []string{at, filepath.Join(t.TempDir(), "out"),
			"--dataset-id", ds, "--version", "2", "--all"}},
	} {
		out, err := runOut(t, run.cmd, append(run.args, "--region", testRegion)...)
		t.Log(run.name, out, err)
		require.NoError(t, err, "%s passes over it:\n%s", run.name, out)
		assert.Contains(t, out, "⚠️", "%s warns of it", run.name)
		assert.Contains(t, out, recordedFormID3168, "%s names it", run.name)
		assert.Contains(t, out, fact, "%s says why", run.name)
		assert.Contains(t, out, "#3168", run.name)
	}

	before := bucketKeys3167(t, e)
	for _, run := range []run{
		{"dataset list", NewDatasetCmd(), []string{"list", at}},
		{"restore --dataset-id", NewRestoreCmd(), []string{at, filepath.Join(t.TempDir(), "out"), "--dataset-id", ds,
			"--all"}},
		{"dataset prune", NewDatasetCmd(), []string{"prune", at, "--dataset-id", ds, "--keep-last", "1", "--force"}},
	} {
		out, err := runOut(t, run.cmd, append(run.args, "--region", testRegion)...)
		t.Log(run.name, out, err)
		require.Error(t, err, "%s can't know the dataset's versions:\n%s", run.name, out)
		assert.Contains(t, err.Error(), recordedFormID3168, "%s names it", run.name)
		assert.Contains(t, err.Error(), fact, "%s says why", run.name)
	}
	err := e.sync(t, writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 3168 a, v3\n"}), prefix)
	require.Error(t, err, "a sync can't know the dataset's newest version")
	assert.Contains(t, err.Error(), fact)
	assert.Equal(t, before, bucketKeys3167(t, e), "nothing is deleted or stored")

	url := at + "/uploads/" + recordedFormID3168
	for _, run := range []run{
		{"restore", NewRestoreCmd(), []string{url, filepath.Join(t.TempDir(), "out"), "--all"}},
		{"verify", NewVerifyCmd(), []string{url}},
		{"list", NewListCmd(), []string{url}},
		{"info", NewInfoCmd(), []string{url}},
	} {
		out, err := runOut(t, run.cmd, append(run.args, "--region", testRegion)...)
		t.Log(run.name, out, err)
		require.Error(t, err, "%s read a manifest that records a removed form:\n%s", run.name, out)
		assert.Equal(t, ExitError, ExitCode(err), out)
		assert.Contains(t, err.Error(), fact)
		assert.True(t, floor.Refused(err), "%s: %v", run.name, err)
		assert.NotContains(t, err.Error(), "not found")
	}
}

// otherSpellingManifest3168 is the key of the manifest a release before
// v0.58.0 stored for upload id at spelling, a spelling of a prefix other
// than its canonical one.
func otherSpellingManifest3168(spelling, id string) string {
	return spelling + "/uploads/" + id + "/" + manifest.ManifestFileNameGZ
}

// assertOtherSpellingRefusal3168 fails t unless err, of a run that printed
// out, is the floor's refusal of key, under another spelling of the prefix,
// exit 1, with its way on once, and not a not-found.
func assertOtherSpellingRefusal3168(t *testing.T, e *uploadEmulator, out string, err error, key string) {
	t.Helper()
	require.Error(t, err, "an upload stored under another spelling of the prefix at %s refuses the run:\n%s", key, out)
	assert.Equal(t, ExitError, ExitCode(err), out)
	msg := err.Error()
	assert.Contains(t, msg, floor.Message)
	assert.Contains(t, msg, "s3://"+e.bucket+"/"+key, "it names the object")
	assert.Contains(t, msg, "#3168")
	assert.NotContains(t, msg, "not found")
	floortest.AssertEachWayOnOnce(t, msg, manifest.PreFloorLayoutWayOn)
}

// TestDestroyers_LookUnderTheOtherSpellingsOfAManifestlessRoot pins #3168
// D2. A release before v0.58.0 wrote an upload under whichever spelling of
// its prefix it was given, and one before v0.52.0 stored a direct upload's
// files under the prefix as path.Join cleaned it, apart from its manifest:
// x/y/uploads/<id>/files/ for x//y. So an upload root at the canonical
// spelling that holds no manifest may hold what a manifest under another
// spelling names. Delete of such an upload, and scuttle of a prefix that
// holds its root, refuse, in a dry run too, naming the manifest there, and
// delete nothing, though the orphan has been quiet long enough to delete;
// so does delete of an upload stored there alone, which isn't not-found.
// Scuttle of a prefix above refuses what it lists under a prefix spelled
// other than canonically (PreFloorListed).
func TestDestroyers_LookUnderTheOtherSpellingsOfAManifestlessRoot(t *testing.T) {
	const id, alone = "20261202-3168c1d2e3f4a5b6", "20261202-3168d1e2f3a4b5c6"
	for _, spelling := range []string{"x3168//y", "x3168/./y", "./x3168/y", "x3168/y/."} {
		t.Run(spelling, func(t *testing.T) {
			e := newUploadEmulator(t)
			src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 3168 a\n"})
			require.NoError(t, e.sync(t, src, "x3168/y"))
			e.putObject(t, "x3168/y/uploads/"+id+"/files/a.txt", "cargoship-test 3168: its manifest is elsewhere\n")
			key := otherSpellingManifest3168(spelling, id)
			plantPreFloor3167(t, e, key)
			plantPreFloor3167(t, e, otherSpellingManifest3168(spelling, alone))
			staleListing(t, nil) // the orphan has been quiet long enough to delete
			before := bucketKeys3167(t, e)
			at := "s3://" + e.bucket + "/x3168/y/uploads/"
			for _, run := range []struct {
				name, key string
				cmd       *cobra.Command
				args      []string
			}{
				{"delete of the orphan", key, NewDeleteCmd(), []string{at + id, "--yes"}},
				{"delete --dry-run of the orphan", key, NewDeleteCmd(), []string{at + id, "--dry-run"}},
				{"delete of an upload stored there alone", otherSpellingManifest3168(spelling, alone), NewDeleteCmd(),
					[]string{at + alone, "--yes"}},
				{"scuttle", key, NewScuttleCmd(), []string{"--bucket", e.bucket, "--prefix", "x3168/y", "--force"}},
				{"scuttle --dry-run", key, NewScuttleCmd(), []string{"--bucket", e.bucket, "--prefix", "x3168/y",
					"--dry-run"}},
			} {
				out, err := runOut(t, run.cmd, append(run.args, "--region", testRegion)...)
				t.Log(run.name, out, err)
				assertOtherSpellingRefusal3168(t, e, out, err, run.key)
				assert.Equal(t, before, bucketKeys3167(t, e), "%s deletes nothing", run.name)
			}
		})
	}

	t.Run("scuttle of a prefix above", func(t *testing.T) {
		e := newUploadEmulator(t)
		key := otherSpellingManifest3168("x3168//y", id)
		plantPreFloor3167(t, e, key)
		before := bucketKeys3167(t, e)
		out, err := runOut(t, NewScuttleCmd(), "--bucket", e.bucket, "--prefix", "x3168", "--force", "--region", testRegion)
		t.Log(out, err)
		assertOtherSpellingRefusal3168(t, e, out, err, key)
		assert.Equal(t, before, bucketKeys3167(t, e))
	})
}

// TestGhostshipPurge_LooksUnderTheOtherSpellingsOfTheDataPrefix pins
// #3168 D2 for scuttle --purge-data: while the uploads/ tree under another
// spelling of the writer's data prefix holds an object, the purge is
// refused before the IAM identity is revoked, and nothing is deleted.
func TestGhostshipPurge_LooksUnderTheOtherSpellingsOfTheDataPrefix(t *testing.T) {
	at := pipeline.WriterPrefix("nas3168", "w1")
	for _, spelling := range []string{"nas3168//writers/w1", "nas3168/writers/./w1"} {
		t.Run(spelling, func(t *testing.T) {
			e := newUploadEmulator(t)
			src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 3168 purge\n"})
			out, err := e.upload(t, src, "nas3168", "--writer-id", "w1")
			require.NoError(t, err, out)
			require.NotEmpty(t, e.keys(t, at), "the writer's data is at its prefix")
			key := otherSpellingManifest3168(spelling, "20261202-3168e1f2a3b4c5d6")
			plantPreFloor3167(t, e, key)
			before := bucketKeys3167(t, e)
			out, err = runGhostship(t, "scuttle", "w1", "--purge-data", "s3://"+e.bucket+"/nas3168", "--yes", "--region",
				testRegion)
			t.Log(out, err)
			assertOtherSpellingRefusal3168(t, e, out, err, key)
			assert.NotContains(t, out, "Revoked IAM identity")
			assert.Equal(t, before, bucketKeys3167(t, e))
		})
	}
}
