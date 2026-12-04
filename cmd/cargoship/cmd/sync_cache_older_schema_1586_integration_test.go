//go:build integration

package cmd

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifestcache"
)

// TestRunOneSync_OlderSchemaCacheKeepsTheDataset pins #1586: a write-only
// writer whose cache entry is at an older schema, as every entry is once
// SchemaVersion is bumped, re-uploaded every file, correctly, but as a NEW
// dataset, because LoadIdentity refused the entry as Load does. The entry's
// dataset identity is still read, so the full version continues the dataset.
func TestRunOneSync_OlderSchemaCacheKeepsTheDataset(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	store, err := manifestcache.NewStore(t.TempDir())
	require.NoError(t, err)
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 1586 a\n", "b.txt": "cargoship-test 1586 b\n"})
	abs, err := filepath.Abs(src)
	require.NoError(t, err)
	p := syncRunParams{
		s3Client: writeOnlyS3(e), bucket: e.bucket, prefix: "fleet/writers/w1", sourcePath: abs, region: testRegion,
		writerID: "w1", storageClass: "STANDARD", shardCount: 2, shardStrategy: "round-robin",
		manifestCache: store,
	}

	res, err := runOneSync(ctx, p)
	require.NoError(t, err)
	require.Equal(t, deltaSourceNone, res.DeltaSource)
	touchFile(t, src, "a.txt", "cargoship-test 1586 a, v2\n", time.Now().Add(-time.Hour))
	res, err = runOneSync(ctx, p)
	require.NoError(t, err)
	require.Equal(t, deltaSourceCache, res.DeltaSource, "the write-only writer diffs against its cache")
	vs := deletionTestVersions(t, e, p.prefix)
	require.Len(t, vs, 2)
	ds := vs[0].DatasetID

	// The entry as the release before a SchemaVersion bump left it.
	rewriteCacheEntryField(t, store, "schema_version", manifestcache.SchemaVersion-1)
	touchFile(t, src, "b.txt", "cargoship-test 1586 b, v3\n", time.Now().Add(-30*time.Minute))
	res, err = runOneSync(ctx, p)
	require.NoError(t, err)
	assert.Equal(t, deltaSourceNone, res.DeltaSource, "an older-schema entry is not diffed against")
	assert.Contains(t, res.CacheNote, "entry schema")
	vs = deletionTestVersions(t, e, p.prefix)
	require.Len(t, vs, 3)
	full := vs[2]
	assert.Equal(t, ds, full.DatasetID, "the full version stays in the dataset")
	assert.Equal(t, 3, full.VersionOrdinal)
	assert.Empty(t, full.PreviousManifestID)
	assert.Len(t, full.Files, 2, "every file is uploaded again")
}
