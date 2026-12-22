//go:build integration

package cmd

import (
	"bytes"
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestSync_AFullVersionInPlaceOfALegacyChainIsNumberedAfterEveryVersion
// pins #2705. A sync of a source whose chain it can't build on, here a
// pre-#1012 version with its chunks at "//" keys (#1642), uploads a full
// version that continues the chain's dataset. It was numbered after that
// chain only. A version of the same dataset recorded for another source
// directory isn't in the chain, as `upload --incremental --prev-manifest`
// of another directory recorded one before v0.52.0 (#1713), and it can be
// numbered higher. The full version then took a number below it, and the
// dataset's HEAD, its highest-numbered head, stayed the other directory's
// version. It is numbered after every version listed, as a --force version
// is.
func TestSync_AFullVersionInPlaceOfALegacyChainIsNumberedAfterEveryVersion(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 2705 a\n", "b.txt": "cargoship-test 2705 b\n"})
	abs, err := filepath.Abs(src)
	require.NoError(t, err)
	legacy := legacySlashedVersion(t, e, abs, "a.txt", "b.txt")

	// Versions 2 and 3 of the legacy version's dataset, recorded for another
	// directory.
	other := t.TempDir()
	known := map[string]bool{legacy.UploadID: true}
	previous := legacy.UploadID
	for i, id := range []string{"20200102-other002", "20200103-other003"} {
		v := &manifest.Manifest{Version: manifest.ManifestVersion, UploadID: id, Bucket: e.bucket, Prefix: "p",
			SourcePath: other, PreviousManifestID: previous, DatasetID: legacy.UploadID, VersionOrdinal: i + 2,
			CreatedAt: legacy.CreatedAt.Add(time.Duration(i+1) * time.Minute)}
		data, err := v.ToJSONCompressed()
		require.NoError(t, err)
		_, err = e.s3.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(e.bucket),
			Key: aws.String("p/uploads/" + id + "/" + manifest.ManifestFileNameGZ), Body: bytes.NewReader(data)})
		require.NoError(t, err)
		known[id], previous = true, id
	}

	require.NoError(t, runSyncCmd(t, e, src, "p"))
	keys := finalManifestKeys(t, e)
	require.Len(t, keys, 4, "%v", keys)
	var full *manifest.Manifest
	for _, k := range keys {
		if id := uploadIDOfManifestKey(k); !known[id] {
			full, err = manifest.DownloadFromS3(ctx, e.s3, e.bucket, "p", id)
			require.NoError(t, err)
		}
	}
	require.NotNil(t, full, "the sync stored a version: %v", keys)
	assert.Empty(t, full.PreviousManifestID, "a full version: it doesn't chain onto unreachable chunks")
	assert.Equal(t, legacy.UploadID, full.DatasetID, "it continues the legacy version's dataset")
	assert.Equal(t, 4, full.VersionOrdinal, "it is numbered after version 3, the other directory's, which the dataset "+
		"holds, so it is the dataset's HEAD")
	assert.Empty(t, full.ReplacesManifestID, "the legacy version isn't a head of the dataset: version 3 continues its line")
}

// TestSync_AFullVersionInPlaceOfAChainNotAllListedContinuesItsDataset pins
// #2726's review. The chain the sync read can hold a version the listing
// doesn't: a parent held rooted, which a release before v0.44.0 stored under
// /x/uploads/<id>/ (#2486), is read there, and no lister walks it. A chain
// written before #521 records no dataset, so its dataset is told by walking
// it to its root, and numbering the full version among the listed manifests
// alone lost the root: the full version started a new dataset, which undid
// #1642, and a prune could take the old chain for an orphan. It is numbered
// among the listed manifests and the chain's.
func TestSync_AFullVersionInPlaceOfAChainNotAllListedContinuesItsDataset(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 2705 a\n", "b.txt": "cargoship-test 2705 b\n"})
	abs, err := filepath.Abs(src)
	require.NoError(t, err)
	put := func(key string, m *manifest.Manifest) {
		t.Helper()
		for _, rel := range []string{"a.txt", "b.txt"} {
			m.Files = append(m.Files, manifest.FileEntry{Path: filepath.Join(abs, rel), Size: 1,
				ModTime: time.Unix(1_600_000_000, 0).UTC(), S3Key: "uploads/" + m.UploadID + "/files/" + rel})
		}
		data, err := m.ToJSONCompressed()
		require.NoError(t, err)
		_, err = e.s3.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(key),
			Body: bytes.NewReader(data)})
		require.NoError(t, err)
	}
	// Two versions from before #521, with no dataset or ordinal: the root
	// held rooted, and the child at the current location.
	root := &manifest.Manifest{Version: manifest.ManifestVersion, UploadID: "20200101-rooted01", Bucket: e.bucket,
		Prefix: "/x", SourcePath: abs, CreatedAt: time.Now().Add(-2 * time.Hour)}
	put("/x/uploads/"+root.UploadID+"/"+manifest.ManifestFileNameGZ, root)
	child := &manifest.Manifest{Version: manifest.ManifestVersion, UploadID: "20200102-child002", Bucket: e.bucket,
		Prefix: "x", SourcePath: abs, PreviousManifestID: root.UploadID, CreatedAt: time.Now().Add(-time.Hour)}
	put("x/uploads/"+child.UploadID+"/"+manifest.ManifestFileNameGZ, child)
	listed, err := manifest.ListAllManifestsWithDecryption(ctx, e.s3, nil, e.bucket, "x")
	require.NoError(t, err)
	require.Len(t, listed, 1, "the test needs a root the listing doesn't hold")

	out, err := runOut(t, NewSyncCmd(), src, "s3://"+e.bucket+"/x", "--region", testRegion)
	require.NoError(t, err, out)
	require.Contains(t, out, "#2141", "a full version in place of a chain with a version held rooted")
	known := map[string]bool{root.UploadID: true, child.UploadID: true}
	var full *manifest.Manifest
	for _, k := range finalManifestKeys(t, e) {
		if id := uploadIDOfManifestKey(k); !known[id] {
			full, err = manifest.DownloadFromS3(ctx, e.s3, e.bucket, "x", id)
			require.NoError(t, err)
		}
	}
	require.NotNil(t, full, "the sync stored a version")
	assert.Empty(t, full.PreviousManifestID, "a full version")
	assert.Equal(t, root.UploadID, full.DatasetID, "it continues the chain's dataset, told by its root")
	assert.Equal(t, 2, full.VersionOrdinal, "after the child, which records no ordinal and counts as version 1")
	assert.Equal(t, child.UploadID, full.ReplacesManifestID, "in place of the child, the dataset's only head")
}
