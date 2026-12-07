//go:build integration

package cmd

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
	"github.com/scttfrdmn/cargoship/pkg/restore"
)

// mixedChain makes the chain #1713 is about under prefix: v1 uploads
// directory A (x.txt, y.txt), and v2, from directory B (the same x.txt, a
// changed y.txt), is an incremental version on it, as `upload --incremental
// --prev-manifest` from another directory made one. chunked packs both into
// chunks. It returns the two versions' manifests.
func (e *uploadEmulator) mixedChain(t *testing.T, prefix string, chunked bool) (m1, m2 *manifest.Manifest) {
	t.Helper()
	ctx := context.Background()
	a, b := filepath.Join(t.TempDir(), "A"), filepath.Join(t.TempDir(), "B")
	for dir, y := range map[string]string{a: "cargoship-test 1713 y, v1\n", b: "cargoship-test 1713 y, v2\n"} {
		require.NoError(t, os.MkdirAll(dir, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "x.txt"), []byte("cargoship-test 1713 x\n"), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "y.txt"), []byte(y), 0o600))
	}
	var args []string
	if chunked {
		args = append(args, "--direct-upload=false")
	}
	out, err := e.upload(t, a, prefix, args...)
	require.NoError(t, err, out)
	v1 := e.newUploadID(t, prefix)
	m1, err = manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, v1)
	require.NoError(t, err)
	const v2 = "20261206-1713000000000002"
	e.incrementalUpload(t, b, prefix, v2, func(cfg *pipeline.PipelineConfig) {
		cfg.SyncType, cfg.PreviousUploadID = manifest.SyncTypeIncremental, v1
		cfg.IncludeOnlyFiles = []string{"y.txt"}
		cfg.DatasetID, cfg.VersionOrdinal = m1.DatasetID, 2
		if chunked {
			pipeline.DisableAutoDirectUpload(cfg)
		}
	})
	m2, err = manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, v2)
	require.NoError(t, err)
	require.Equal(t, v1, m2.PreviousManifestID)
	require.NotEqual(t, m1.SourcePath, m2.SourcePath, "the two versions record different roots")
	return m1, m2
}

// TestPrune_RefusesToCompactAChainOfTwoSourceRoots pins #1713's review: a
// prune that keeps v2 and removes v1 compacts v2, rewriting it as the merged
// chain with no parent and v2's source root. That bakes both roots into one
// manifest, so the readers' chain check saw one version, and restore neither
// refused nor warned, yet still brought back the file v2 replaced and wrote
// A's files under their whole path. Prune now refuses to compact such a
// chain, in a dry run too, unless --allow-mixed-roots.
func TestPrune_RefusesToCompactAChainOfTwoSourceRoots(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	const prefix = "mixed-prune-1713"
	m1, m2 := e.mixedChain(t, prefix, false)
	base := "s3://" + e.bucket + "/" + prefix
	prune := func(extra ...string) []string {
		return append([]string{"prune", base, "--dataset-id", m1.DatasetID, "--keep-last", "1", "--region", testRegion}, extra...)
	}

	before := e.keys(t, prefix)
	for _, mode := range []string{"--dry-run", "--force"} {
		out, err := runOut(t, NewDatasetCmd(), prune(mode)...)
		if assert.Error(t, err, "%s: prune compacted a chain of two source roots into one manifest:\n%s", mode, out) {
			t.Logf("%s: %v", mode, err)
			assert.ErrorContains(t, err, "--allow-mixed-roots")
			assert.ErrorContains(t, err, m1.SourcePath+" in "+m1.UploadID, "the refusal names each root and its versions")
			assert.ErrorContains(t, err, m2.SourcePath+" in "+m2.UploadID)
		}
		assert.ElementsMatch(t, before, e.keys(t, prefix), "%s: a refused prune changes nothing", mode)
	}

	// Asked to, it compacts.
	out, err := runOut(t, NewDatasetCmd(), prune("--force", "--allow-mixed-roots")...)
	require.NoError(t, err, out)
	compacted, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, m2.UploadID)
	require.NoError(t, err)
	require.Empty(t, compacted.PreviousManifestID, "v2 was compacted")
	_, err = manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, m1.UploadID)
	require.True(t, manifest.IsNotFound(err), "v1 was pruned: %v", err)
}

// TestReaders_ACompactedChainOfTwoSourceRootsIsLoud pins the read side of
// #1713's review: a chain of two source roots that a prune compacted, before
// v0.52.0 or with --allow-mixed-roots, is one manifest with no parent, so
// MixedSourceRoots sees one version, and restore wrote it silently. Readers
// now see the files that aren't under the root it records, and restore
// refuses it as it refuses the chain.
func TestReaders_ACompactedChainOfTwoSourceRootsIsLoud(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	const prefix = "mixed-compacted-1713"
	m1, m2 := e.mixedChain(t, prefix, false)
	// v2 rewritten as compactVersion rewrites it.
	compacted := manifest.MergeChain([]*manifest.Manifest{m2, m1})
	compacted.PreviousManifestID, compacted.SyncType = "", manifest.SyncTypeFull
	require.NoError(t, compacted.UploadToS3(ctx, e.s3, true))

	url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + m2.UploadID
	dest := t.TempDir()
	out, err := runOut(t, NewRestoreCmd(), url, dest, "--all", "--region", testRegion)
	if assert.Error(t, err, "restore of a compacted chain of two roots went ahead without a word:\n%s", out) {
		t.Log(err)
		assert.ErrorContains(t, err, "--allow-mixed-roots")
		assert.ErrorContains(t, err, m2.SourcePath, "the refusal names the root it records")
		assert.ErrorContains(t, err, m1.SourcePath, "and a file outside it")
	}
	entries, err := os.ReadDir(dest)
	require.NoError(t, err)
	assert.Empty(t, entries, "a refused restore writes nothing")

	for name, c := range map[string]func() (string, error){
		"list":   func() (string, error) { return runOut(t, NewListCmd(), url, "--region", testRegion) },
		"verify": func() (string, error) { return runOut(t, NewVerifyCmd(), url, "--region", testRegion) },
	} {
		out, err := c()
		require.NoError(t, err, out)
		assert.Contains(t, out, "aren't under the source root", "%s says so:\n%s", name, out)
	}

	dest = t.TempDir()
	out, err = runOut(t, NewRestoreCmd(), url, dest, "--all", "--allow-mixed-roots", "--region", testRegion)
	require.NoError(t, err, out)
	got, err := os.ReadFile(filepath.Join(dest, "y.txt"))
	require.NoError(t, err, out)
	assert.Equal(t, "cargoship-test 1713 y, v2\n", string(got), "v2's y.txt is at the root")
}

// TestDownload_AChainOfTwoSourceRootsNeedsTheFlag pins #1713's review:
// `download` with no selector writes every file, as `restore --all` does,
// yet only warned about a chain of two source roots. It refuses now unless
// --allow-mixed-roots. #1735's review: so does a selector that selects a file
// outside the version's root, such as `--pattern '*'`; a selection under it
// is only warned.
func TestDownload_AChainOfTwoSourceRootsNeedsTheFlag(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "mixed-download-1713"
	m1, m2 := e.mixedChain(t, prefix, false)
	url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + m2.UploadID

	dest := t.TempDir()
	out, err := runOut(t, NewDownloadCmd(), url, dest, "--region", testRegion)
	if assert.Error(t, err, "download wrote every file of a chain of two roots:\n%s", out) {
		t.Log(err)
		assert.ErrorContains(t, err, "--allow-mixed-roots")
		assert.ErrorContains(t, err, m1.SourcePath)
		assert.ErrorContains(t, err, m2.SourcePath)
	}
	entries, err := os.ReadDir(dest)
	require.NoError(t, err)
	assert.Empty(t, entries, "a refused download writes nothing")

	// #1735 review, item 4: by the files selected, not by whether a selector
	// was given. '*' selects every file, and y.txt selects A's copy, which
	// v2 replaced, beside B's.
	for _, sel := range [][]string{{"--pattern", "*"}, {"--pattern", "y.txt"}, {"--pattern", "*", "--dry-run"},
		{"--files", filepath.Join(m1.SourcePath, "x.txt")}} {
		dest := t.TempDir()
		out, err := runOut(t, NewDownloadCmd(), append([]string{url, dest, "--region", testRegion}, sel...)...)
		if assert.Error(t, err, "%q downloaded files outside v2's root:\n%s", sel, out) {
			t.Logf("%q: %v", sel, err)
			assert.ErrorContains(t, err, "--allow-mixed-roots")
			assert.ErrorContains(t, err, m2.SourcePath, "the root v2 records")
			assert.ErrorContains(t, err, m1.SourcePath, "and a selected file outside it")
		}
		entries, err := os.ReadDir(dest)
		require.NoError(t, err)
		assert.Empty(t, entries, "%q: a refused download writes nothing", sel)
	}

	// A selection under v2's root goes ahead, with the warning.
	dest = t.TempDir()
	out, err = runOut(t, NewDownloadCmd(), url, dest, "--files", filepath.Join(m2.SourcePath, "y.txt"), "--region", testRegion)
	require.NoError(t, err, "a selection under the version's root is only warned:\n%s", out)
	assert.Contains(t, out, "source roots")
	got, err := os.ReadFile(filepath.Join(dest, "y.txt"))
	require.NoError(t, err, out)
	assert.Equal(t, "cargoship-test 1713 y, v2\n", string(got))

	for _, sel := range [][]string{nil, {"--pattern", "*"}} {
		out, err = runOut(t, NewDownloadCmd(), append([]string{url, t.TempDir(), "--allow-mixed-roots", "--region", testRegion}, sel...)...)
		require.NoError(t, err, "%q: %s", sel, out)
	}
}

// TestRestoreJobsDownload_MixedRoots pins #1713's review for a restore that
// waits on a Glacier retrieval. `restore jobs download` writes the job's
// files, yet only warned about a chain of two source roots. restore
// --allow-mixed-roots now saves the flag with its job, as --allow-relocated
// is (#1619), and the download goes ahead; a job saved without it, as every
// job before v0.52.0 was, is refused unless the download passes the flag,
// and stays ready for that run.
func TestRestoreJobsDownload_MixedRoots(t *testing.T) {
	t.Run("the restore's flag is saved with its job", func(t *testing.T) {
		e := newUploadEmulator(t)
		t.Setenv("XDG_DATA_HOME", t.TempDir()) // the job store, this test's alone
		const prefix = "mixed-job-1713"
		_, m2 := e.mixedChain(t, prefix, true)
		chunks := chunkKeysOf(e.keys(t, prefix))
		require.NotEmpty(t, chunks)
		thaw := e.freeze(t, chunks...)
		proxy := newGlacierProxy(t)
		t.Setenv("AWS_ENDPOINT_URL", proxy.url)

		url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + m2.UploadID
		dest := t.TempDir()
		out, err := runOut(t, NewRestoreCmd(), url, dest, "--region", testRegion, "--all", "--allow-mixed-roots")
		require.Error(t, err, out)
		require.Equal(t, ExitPending, ExitCode(err), "%v\n%s", err, out)

		thaw()
		store, job := onlyJob(t)
		job.Status = restore.JobStatusReady
		require.NoError(t, store.Save(job))
		out, err = runOut(t, newRestoreJobsDownloadCmd(), job.ID)
		require.NoError(t, err, "the download repeats the restore, --allow-mixed-roots included:\n%s", out)
		_, job = onlyJob(t)
		assert.Equal(t, restore.JobStatusComplete, job.Status)
	})

	t.Run("a job saved without it", func(t *testing.T) {
		e := newUploadEmulator(t)
		t.Setenv("XDG_DATA_HOME", t.TempDir())
		const prefix = "mixed-old-job-1713"
		m1, m2 := e.mixedChain(t, prefix, false)
		url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + m2.UploadID
		store, err := restore.NewDefaultStore()
		require.NoError(t, err)
		dest := t.TempDir()
		job := &restore.Job{ID: "c5f4e3d2a1b0c9d8", Status: restore.JobStatusReady, S3URL: url, OutputDir: dest,
			Prefix: prefix, UploadID: m2.UploadID, Region: testRegion, Bucket: e.bucket, Tier: "Standard", RestoreDays: 1,
			Selection: restore.SelectionCriteria{FilePaths: allFilePaths(manifest.MergeChain([]*manifest.Manifest{m2, m1}))},
			CreatedAt: time.Now()}
		require.NoError(t, store.Save(job))

		out, err := runOut(t, newRestoreJobsDownloadCmd(), job.ID)
		if assert.Error(t, err, "the job's download wrote a chain of two roots:\n%s", out) {
			t.Log(err)
			assert.ErrorContains(t, err, "--allow-mixed-roots")
		}
		_, job = onlyJob(t)
		assert.Equal(t, restore.JobStatusReady, job.Status, "a refused download leaves the job ready for a run with the flag: %s", job.Error)
		entries, err := os.ReadDir(dest)
		require.NoError(t, err)
		assert.Empty(t, entries, "a refused download writes nothing")

		out, err = runOut(t, newRestoreJobsDownloadCmd(), job.ID, "--allow-mixed-roots")
		require.NoError(t, err, out)
		_, job = onlyJob(t)
		assert.Equal(t, restore.JobStatusComplete, job.Status)
	})
}
