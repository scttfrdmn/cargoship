//go:build integration

package cmd

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	awsmiddleware "github.com/aws/aws-sdk-go-v2/aws/middleware"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"
	"github.com/aws/smithy-go/middleware"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/manifestcache"
)

// TestSync_ForceKeepsTheDataset pins #1454: `sync --force` uploaded a full
// version as a NEW dataset, so the directory's history split in two and
// `restore --dataset-id` on the old dataset no longer reached the newest data.
// The help said only "ignore previous manifest". The full version now
// continues the dataset, as the next version number with no previous link,
// and it is safe to prune and restore.
func TestSync_ForceKeepsTheDataset(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "force-dataset"
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test a\n", "b.txt": "cargoship-test b\n"})
	require.NoError(t, e.sync(t, src, prefix))
	touchFile(t, src, "a.txt", "cargoship-test a, v2\n", time.Now().Add(5*time.Minute))
	require.NoError(t, e.sync(t, src, prefix))
	vs := deletionTestVersions(t, e, prefix)
	require.Len(t, vs, 2)
	ds := vs[0].DatasetID
	require.NotEmpty(t, ds)
	assert.Empty(t, vs[1].ReplacesManifestID, "an incremental version replaces nothing")
	head := vs[1].UploadID

	require.NoError(t, e.sync(t, src, prefix, "--force"))
	vs = deletionTestVersions(t, e, prefix)
	require.Len(t, vs, 3)
	full := vs[2]
	assert.Equal(t, ds, full.DatasetID, "a forced full version stays in the dataset")
	assert.Equal(t, 3, full.VersionOrdinal)
	assert.Empty(t, full.PreviousManifestID, "it builds on nothing")
	assert.Equal(t, head, full.ReplacesManifestID, "#1890 review rounds 3, 4: it records the HEAD it replaced, the only head")
	assert.Equal(t, manifest.SyncTypeFull, full.SyncType)
	assert.Len(t, full.Files, 2, "every file is uploaded again")

	// The next sync builds on it.
	touchFile(t, src, "b.txt", "cargoship-test b, v4\n", time.Now().Add(10*time.Minute))
	require.NoError(t, e.sync(t, src, prefix))
	vs = deletionTestVersions(t, e, prefix)
	require.Len(t, vs, 4)
	assert.Equal(t, full.UploadID, vs[3].PreviousManifestID)
	assert.Equal(t, 4, vs[3].VersionOrdinal)
	assert.Empty(t, vs[3].ReplacesManifestID, "a version that builds on one replaces nothing")

	// Pruning to the newest two drops the versions before the full one and
	// leaves HEAD restorable.
	base := "s3://" + e.bucket + "/" + prefix
	out, err := runOut(t, NewDatasetCmd(), "prune", base, "--dataset-id", ds, "--keep-last", "2", "--force", "--region", testRegion)
	require.NoError(t, err, out)
	assert.Len(t, deletionTestVersions(t, e, prefix), 2, out)
	dest := t.TempDir()
	out, err = runOut(t, NewRestoreCmd(), base, dest, "--dataset-id", ds, "--all", "--region", testRegion)
	require.NoError(t, err, out)
	for name, want := range map[string]string{"a.txt": "cargoship-test a, v2\n", "b.txt": "cargoship-test b, v4\n"} {
		got, err := os.ReadFile(filepath.Join(dest, name))
		require.NoError(t, err, out)
		assert.Equal(t, want, string(got))
	}

	// #1890 review round 4: the full version and the one that builds on it
	// are one line, though the version the full one recorded is pruned, so
	// another --force records the HEAD, the only head.
	vs = deletionTestVersions(t, e, prefix)
	require.Len(t, vs, 2)
	head = vs[1].UploadID
	require.NoError(t, e.sync(t, src, prefix, "--force"))
	vs = deletionTestVersions(t, e, prefix)
	require.Len(t, vs, 3)
	assert.Equal(t, head, vs[2].ReplacesManifestID, "it records the HEAD it replaced, the only head")
}

// TestSync_ForceIsHeadOfAForkedDataset: in a forked dataset another branch can
// be numbered higher than the version sync finds, and HEAD is the highest
// version, so a forced full version numbered after the version it replaces
// would not be HEAD. It is numbered after the dataset's highest version.
//
// #1890 review round 4 (I1): it recorded that HEAD as the version it
// replaced (ReplacesManifestID), so `dataset prune` took it to continue the
// branch's line, which may be another writer's, as when two agents share a
// writer id: a delete recorded after it excused that writer's only copy of
// a file. In a dataset with more than one head it records none, and
// continues no line.
func TestSync_ForceIsHeadOfAForkedDataset(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	const prefix = "force-fork"
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test a\n"})
	require.NoError(t, e.sync(t, src, prefix))
	touchFile(t, src, "a.txt", "cargoship-test a, v2\n", time.Now().Add(5*time.Minute))
	require.NoError(t, e.sync(t, src, prefix))
	vs := deletionTestVersions(t, e, prefix)
	require.Len(t, vs, 2)

	// Another branch off v1, numbered 5 and stamped before v2.
	branch := *vs[1]
	branch.UploadID = "20261201-0b0b0b0b"
	branch.VersionOrdinal = 5
	require.True(t, vs[1].CreatedAt.After(vs[0].CreatedAt))
	branch.CreatedAt = vs[0].CreatedAt.Add(vs[1].CreatedAt.Sub(vs[0].CreatedAt) / 2)
	require.NoError(t, branch.UploadToS3(ctx, e.s3, true))

	known := map[string]bool{vs[0].UploadID: true, vs[1].UploadID: true, branch.UploadID: true}
	ds := vs[0].DatasetID
	require.NoError(t, e.sync(t, src, prefix, "--force"))
	vs = deletionTestVersions(t, e, prefix)
	require.Len(t, vs, 4)
	var full *manifest.Manifest
	for _, m := range vs {
		if !known[m.UploadID] {
			full = m
		}
	}
	require.NotNil(t, full)
	assert.Equal(t, ds, full.DatasetID)
	assert.Equal(t, 6, full.VersionOrdinal, "numbered after the dataset's highest version, so it is HEAD")
	assert.Empty(t, full.ReplacesManifestID,
		"#1890 review round 4: v2 and the branch are both heads, so it records neither")
}

// TestRunOneSync_ExpiredCacheKeepsTheDataset pins #1454 for a fleet agent: a
// write-only writer whose manifest cache entry passed its 30-day trust window
// re-uploaded every file, correctly, but as a NEW dataset, so a quiet share
// split its history in two each month. The full version now continues the
// dataset the expired entry names.
func TestRunOneSync_ExpiredCacheKeepsTheDataset(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	store, err := manifestcache.NewStore(t.TempDir())
	require.NoError(t, err)
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test a\n", "b.txt": "cargoship-test b\n"})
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
	touchFile(t, src, "a.txt", "cargoship-test a, v2\n", time.Now().Add(-time.Hour))
	res, err = runOneSync(ctx, p)
	require.NoError(t, err)
	require.Equal(t, deltaSourceCache, res.DeltaSource, "the write-only writer diffs against its cache")
	vs := deletionTestVersions(t, e, p.prefix)
	require.Len(t, vs, 2)
	ds := vs[0].DatasetID

	backdateCacheEntry(t, store, manifestcache.DefaultMaxAge+24*time.Hour)
	touchFile(t, src, "b.txt", "cargoship-test b, v3\n", time.Now().Add(-30*time.Minute))
	res, err = runOneSync(ctx, p)
	require.NoError(t, err)
	assert.Equal(t, deltaSourceNone, res.DeltaSource, "an expired entry is not diffed against")
	assert.NotEmpty(t, res.CacheNote)
	vs = deletionTestVersions(t, e, p.prefix)
	require.Len(t, vs, 3)
	full := vs[2]
	assert.Equal(t, ds, full.DatasetID, "the full version stays in the dataset")
	assert.Equal(t, 3, full.VersionOrdinal)
	assert.Empty(t, full.PreviousManifestID)
	assert.Equal(t, vs[1].UploadID, full.ReplacesManifestID, "#1890 review round 3: it records the version the entry named")
	assert.Len(t, full.Files, 2, "every file is uploaded again")
}

// writeOnlyS3 is a client for the emulator that may write but not read, like a
// fleet writer's role (#1024): every List, Get and Head is AccessDenied.
func writeOnlyS3(e *uploadEmulator) *s3.Client {
	deny := middleware.InitializeMiddlewareFunc("writeOnly", func(ctx context.Context, in middleware.InitializeInput,
		next middleware.InitializeHandler) (middleware.InitializeOutput, middleware.Metadata, error) {
		switch awsmiddleware.GetOperationName(ctx) {
		case "ListObjectsV2", "GetObject", "HeadObject":
			return middleware.InitializeOutput{}, middleware.Metadata{},
				&smithy.GenericAPIError{Code: "AccessDenied", Message: "Access Denied"}
		}
		return next.HandleInitialize(ctx, in)
	})
	return s3.New(e.s3.Options(), func(o *s3.Options) {
		o.APIOptions = append(o.APIOptions, func(st *middleware.Stack) error {
			return st.Initialize.Add(deny, middleware.After)
		})
	})
}
