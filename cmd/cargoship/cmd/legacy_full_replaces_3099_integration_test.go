//go:build integration

package cmd

import (
	"context"
	"io"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestRunOneSync_AFullVersionOfALegacyChainReadsAsSyncsDoes pins #3099. In
// place of a chain with a version held rooted (#2141), or with legacy chunks
// (#1642), sync's full version records the version it replaced (#2726) and
// the time a read by date counts that version from (#3053). A fleet cycle's
// recorded neither: resolveSyncPredecessor returned it no listing, as the
// chain is held by legacyChunksError. So a read by date between the replaced
// version's time and the full version's own took the cycle's full version,
// and nothing of sync's. Both now record them, so `restore --as-of` reads the
// same on both paths, while the replaced version is stored and once it is
// gone.
func TestRunOneSync_AFullVersionOfALegacyChainReadsAsSyncsDoes(t *testing.T) {
	reads := map[string][]string{}
	for _, path := range []string{"sync", "cycle"} {
		t.Run(path, func(t *testing.T) {
			reads[path] = legacyFullVersionReads3099(t, path == "cycle")
		})
	}
	require.Len(t, reads, 2)
	assert.Equal(t, reads["sync"], reads["cycle"], "restore --as-of reads the same on both paths")
}

// legacyFullVersionReads3099 stores, by sync or by a fleet cycle, v1, dated
// 2099-01-01 by a writer whose clock was ahead and then held rooted, and a
// full version F in place of it. It returns what restore --as-of a date
// between F's own time and v1's reads (resolveDatasetVersion, restore.go's
// selection), with v1 stored, and with v1's manifest gone.
func legacyFullVersionReads3099(t *testing.T, cycle bool) []string {
	t.Helper()
	e := newVersionedUploadEmulator(t)
	ctx := context.Background()
	src := writeSourceTree(t, map[string]string{"old.txt": "cargoship-test 3099 old\n"})
	prefix := "x3099"
	var p syncRunParams
	if cycle {
		p = fleetCycleParams(t, e, src, e.s3)
		prefix = p.prefix
	}
	store := func() string {
		t.Helper()
		if cycle {
			res, err := runOneSync(ctx, p)
			require.NoError(t, err)
			return res.Result.UploadID
		}
		known := uploadIDs(e.keys(t, prefix), prefix)
		require.NoError(t, e.sync(t, src, prefix))
		return e.newUploadID(t, prefix, known...)
	}
	v1 := store()
	e.redate3053(t, prefix, v1, "2099-01-01T00:00:00Z")
	e.rootUpload(t, prefix, v1)
	touchFile(t, src, "new.txt", "cargoship-test 3099 new\n", time.Now().Add(-time.Hour))
	f := store()

	mf, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, f)
	require.NoError(t, err)
	require.Equal(t, manifest.SyncTypeFull, mf.SyncType, "a full version in place of the chain")
	assert.Equal(t, 2, mf.VersionOrdinal)
	assert.Equal(t, v1, mf.ReplacesManifestID, "it records the version it replaced")
	assert.Equal(t, "2099-01-01T00:00:00Z", mf.NotBefore.UTC().Format(time.RFC3339),
		"and the time a read counts that version from")

	asOf := time.Date(2098, 6, 1, 23, 59, 59, 0, time.UTC)
	require.True(t, mf.CreatedAt.Before(asOf), "the date is after F's own time")
	read := func() string {
		t.Helper()
		sel, err := resolveDatasetVersion(ctx, io.Discard, e.s3, e.kms, e.bucket, prefix, mf.DatasetID, 0, asOf)
		switch {
		case err != nil:
			require.ErrorContains(t, err, "has no version at or before 2098-06-01")
			return "none"
		case sel.UploadID == f:
			return "the full version"
		case sel.UploadID == v1:
			return "the version it replaced"
		}
		return sel.UploadID
	}
	stored := read()
	_, err = e.s3.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(e.bucket),
		Key: aws.String(manifest.UploadsPrefix(prefix) + v1 + "/" + manifest.ManifestFileNameGZ)})
	require.NoError(t, err)
	gone := read()
	assert.Equal(t, "none", stored, "a date before v1's time takes nothing of the line v1 began")
	assert.Equal(t, "none", gone, "nor once v1 is gone: F counts from its not_before")
	return []string{stored, gone}
}
