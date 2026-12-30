//go:build integration

package cmd

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestSync_ForceOnAnEmptiedSourceIsRefused pins #1642 item 1. `sync --force
// --allow-empty-source` of a source emptied since its dataset was backed up
// recorded nothing and reported "unchanged": a full version of nothing has no
// changes, so the dataset's newest version still held every file. It is
// refused, and the refusal names the sync that records the deletes.
func TestSync_ForceOnAnEmptiedSourceIsRefused(t *testing.T) {
	e := newUploadEmulator(t)
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test a\n", "sub/b.txt": "cargoship-test b\n"})
	const prefix = "force-empty-1642"
	require.NoError(t, runSyncCmd(t, e, src, prefix))
	require.Len(t, deletionTestVersions(t, e, prefix), 1)

	emptyDir(t, src)
	out, err := runOut(t, NewSyncCmd(), src, "s3://"+e.bucket+"/"+prefix, "--region", testRegion,
		"--force", "--allow-empty-source", "--json")
	require.Error(t, err, "a full version of an emptied source must not report unchanged:\n%s", out)
	t.Log(err)
	assert.Contains(t, err.Error(), "--track-deletes", "the refusal names the sync that records the deletes")
	assert.Len(t, deletionTestVersions(t, e, prefix), 1, "nothing is recorded")
}

// legacySlashedVersion stores, under "p//uploads/", a pre-#1012 chunked
// version of the source at abs, which names files, with chunks a restore
// can't reach. Each file that exists under abs is named as it is there.
func legacySlashedVersion(t *testing.T, e *uploadEmulator, abs string, files ...string) *manifest.Manifest {
	t.Helper()
	return legacySlashedVersionAt(t, e, "p", abs, files...)
}

// legacySlashedVersionAt is legacySlashedVersion under prefix.
func legacySlashedVersionAt(t *testing.T, e *uploadEmulator, prefix, abs string, files ...string) *manifest.Manifest {
	t.Helper()
	legacy := &manifest.Manifest{Version: manifest.ManifestVersion, UploadID: "20200101-legacy01", Bucket: e.bucket,
		Prefix: prefix + "/", SourcePath: abs, CreatedAt: time.Now().Add(-time.Hour),
		Chunks: []manifest.ChunkEntry{{ID: 0, S3Key: "uploads/20200101-legacy01/shard-0/chunk-0.tar.zst"}}}
	for _, rel := range files {
		f := manifest.FileEntry{Path: filepath.Join(abs, rel), Size: 1, ModTime: time.Unix(1_600_000_000, 0).UTC(),
			S3Key: legacy.Chunks[0].S3Key}
		if fi, err := os.Stat(filepath.Join(abs, rel)); err == nil {
			f.Size, f.ModTime = fi.Size(), fi.ModTime()
		}
		legacy.Files = append(legacy.Files, f)
	}
	data, err := legacy.ToJSONCompressed()
	require.NoError(t, err)
	_, err = e.s3.PutObject(context.Background(), &s3.PutObjectInput{Bucket: aws.String(e.bucket),
		Key: aws.String(prefix + "//uploads/20200101-legacy01/" + manifest.ManifestFileNameGZ), Body: bytes.NewReader(data)})
	require.NoError(t, err)
	return legacy
}

// TestSync_LegacySlashedPredecessorsFullVersionContinuesItsDataset pins
// #1642 item 2. A chain with unreachable legacy "//" chunks gets a full
// version (#1012), and it started a new dataset, though #1454 keeps a full
// version in its dataset.
func TestSync_LegacySlashedPredecessorsFullVersionContinuesItsDataset(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test a\n", "b.txt": "cargoship-test b\n"})
	abs, err := filepath.Abs(src)
	require.NoError(t, err)
	legacy := legacySlashedVersion(t, e, abs, "a.txt", "b.txt")

	require.NoError(t, runSyncCmd(t, e, src, "p"))
	keys := finalManifestKeys(t, e)
	require.Len(t, keys, 2, "%v", keys)
	for _, k := range keys {
		id := uploadIDOfManifestKey(k)
		if id == legacy.UploadID {
			continue
		}
		m, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, "p", id)
		require.NoError(t, err)
		assert.Empty(t, m.PreviousManifestID, "a full version: it doesn't chain onto unreachable chunks")
		assert.Equal(t, legacy.UploadID, m.DatasetID, "it continues the legacy version's dataset")
		assert.Equal(t, 2, m.VersionOrdinal)
		assert.Equal(t, legacy.UploadID, m.ReplacesManifestID,
			"#1890 review round 4: it records the version it replaced, the dataset's only head")
	}
}

// TestSync_ALegacyChainsFullVersionInAForkRecordsNone (#1890 review round
// 4): two versions build on a legacy "//" version, as two agents under one
// writer id write them, so the full version a sync uploads in place of the
// newest records neither. The chain it replaces is a single line, but the
// dataset, every version stored, forks.
func TestSync_ALegacyChainsFullVersionInAForkRecordsNone(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test a\n", "b.txt": "cargoship-test b\n"})
	abs, err := filepath.Abs(src)
	require.NoError(t, err)
	legacy := legacySlashedVersion(t, e, abs, "a.txt", "b.txt")
	known := map[string]bool{legacy.UploadID: true}
	for i, id := range []string{"20200102-legacy02", "20200103-legacy03"} {
		child := &manifest.Manifest{Version: manifest.ManifestVersion, UploadID: id, Bucket: e.bucket, Prefix: "p/",
			SourcePath: abs, PreviousManifestID: legacy.UploadID, CreatedAt: legacy.CreatedAt.Add(time.Duration(i+1) * time.Minute)}
		data, err := child.ToJSONCompressed()
		require.NoError(t, err)
		_, err = e.s3.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(e.bucket),
			Key: aws.String("p/uploads/" + id + "/" + manifest.ManifestFileNameGZ), Body: bytes.NewReader(data)})
		require.NoError(t, err)
		known[id] = true
	}

	require.NoError(t, runSyncCmd(t, e, src, "p"))
	keys := finalManifestKeys(t, e)
	require.Len(t, keys, 4, "%v", keys)
	for _, k := range keys {
		id := uploadIDOfManifestKey(k)
		if known[id] {
			continue
		}
		m, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, "p", id)
		require.NoError(t, err)
		assert.Empty(t, m.PreviousManifestID, "a full version: it doesn't chain onto unreachable chunks")
		assert.Equal(t, legacy.UploadID, m.DatasetID, "it continues the legacy version's dataset")
		assert.Empty(t, m.ReplacesManifestID, "the dataset forks, so it records neither head")
	}
}

// TestSync_LegacySlashedPredecessorsFullVersionIsGuarded pins #1642 item 2:
// the full version that replaces a legacy "//" chain skipped the deletion
// guard (#1639), so one that left out most of the dataset went ahead.
func TestSync_LegacySlashedPredecessorsFullVersionIsGuarded(t *testing.T) {
	e := newUploadEmulator(t)
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test a\n"})
	abs, err := filepath.Abs(src)
	require.NoError(t, err)
	legacySlashedVersion(t, e, abs, "a.txt", "b.txt", "c.txt", "d.txt")

	err = runSyncCmd(t, e, src, "p")
	require.Error(t, err, "a full version that leaves out 3 of the dataset's 4 files must be refused")
	t.Log(err)
	assert.Contains(t, err.Error(), "--max-delete-percent")
	assert.Len(t, finalManifestKeys(t, e), 1, "nothing is recorded")
}

// TestRunOneSync_LegacySlashedPredecessorsFullVersionContinuesItsDataset:
// #1642 item 2 for a ghostship writer that reads its versions from S3. The
// legacy chain resolves as no previous version, and the cycle's full version
// started a new dataset. It continues the chain's, as a full version after
// an expired cache entry does (#1454).
func TestRunOneSync_LegacySlashedPredecessorsFullVersionContinuesItsDataset(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test a\n", "b.txt": "cargoship-test b\n"})
	p := fleetCycleParams(t, e, src, e.s3)
	legacy := legacySlashedVersionAt(t, e, p.prefix, p.sourcePath, "a.txt", "b.txt")

	res, err := runOneSync(ctx, p)
	require.NoError(t, err)
	require.Equal(t, manifest.SyncTypeFull, res.SyncType)
	m, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, p.prefix, res.Result.UploadID)
	require.NoError(t, err)
	assert.Empty(t, m.PreviousManifestID, "a full version: it doesn't chain onto unreachable chunks")
	assert.Equal(t, legacy.UploadID, m.DatasetID, "it continues the legacy version's dataset")
	assert.Equal(t, 2, m.VersionOrdinal)
	// #3099: a cycle of a chain with legacy chunks lists its versions, as
	// sync does, so it records the version it replaced when that is the
	// dataset's only head (#1890 review round 4). It listed none, and so
	// recorded none, where sync's full version recorded it.
	assert.Equal(t, legacy.UploadID, m.ReplacesManifestID,
		"it records the version it replaced, the dataset's only head, as sync's does")
}

// TestRunOneSync_ALegacyChainsFullVersionInAForkRecordsNone is
// TestSync_ALegacyChainsFullVersionInAForkRecordsNone for a cycle (#3099):
// two versions build on a legacy "//" version, as two agents under one
// writer id write them, so the cycle's full version in place of the newest
// records neither, as sync's does (#1890 review round 4).
func TestRunOneSync_ALegacyChainsFullVersionInAForkRecordsNone(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test a\n", "b.txt": "cargoship-test b\n"})
	p := fleetCycleParams(t, e, src, e.s3)
	legacy := legacySlashedVersionAt(t, e, p.prefix, p.sourcePath, "a.txt", "b.txt")
	for i, id := range []string{"20200102-legacy02", "20200103-legacy03"} {
		child := &manifest.Manifest{Version: manifest.ManifestVersion, UploadID: id, Bucket: e.bucket,
			Prefix: p.prefix + "/", SourcePath: p.sourcePath, PreviousManifestID: legacy.UploadID,
			CreatedAt: legacy.CreatedAt.Add(time.Duration(i+1) * time.Minute)}
		data, err := child.ToJSONCompressed()
		require.NoError(t, err)
		_, err = e.s3.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(e.bucket),
			Key: aws.String(p.prefix + "/uploads/" + id + "/" + manifest.ManifestFileNameGZ), Body: bytes.NewReader(data)})
		require.NoError(t, err)
	}

	res, err := runOneSync(ctx, p)
	require.NoError(t, err)
	require.Equal(t, manifest.SyncTypeFull, res.SyncType)
	m, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, p.prefix, res.Result.UploadID)
	require.NoError(t, err)
	assert.Empty(t, m.PreviousManifestID, "a full version: it doesn't chain onto unreachable chunks")
	assert.Equal(t, legacy.UploadID, m.DatasetID, "it continues the legacy version's dataset")
	assert.Empty(t, m.ReplacesManifestID, "the dataset forks, so it records neither head")
	assert.True(t, m.NotBefore.IsZero(), "nor a time it replaced")
}
