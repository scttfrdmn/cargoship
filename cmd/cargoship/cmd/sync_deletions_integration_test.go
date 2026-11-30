//go:build integration

package cmd

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/manifestcache"
)

// deletionTestVersions returns the manifests under prefix, oldest first.
func deletionTestVersions(t *testing.T, e *uploadEmulator, prefix string) []*manifest.Manifest {
	t.Helper()
	var out []*manifest.Manifest
	for _, k := range e.keys(t, prefix) {
		rest, ok := strings.CutPrefix(k, prefix+"/uploads/")
		if !ok {
			continue
		}
		id, name, ok := strings.Cut(rest, "/")
		if !ok || name != manifest.ManifestFileNameGZ {
			continue
		}
		m, err := manifest.DownloadFromS3(context.Background(), e.s3, e.bucket, prefix, id)
		require.NoError(t, err)
		out = append(out, m)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
	return out
}

// effectivePaths resolves m's chain and returns its file paths, sorted.
func effectivePaths(t *testing.T, e *uploadEmulator, prefix string, m *manifest.Manifest) []string {
	t.Helper()
	eff, err := manifest.ResolveEffective(context.Background(), m, func(ctx context.Context, id string) (*manifest.Manifest, error) {
		return manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, id)
	})
	require.NoError(t, err)
	var paths []string
	for _, f := range eff.Files {
		paths = append(paths, filepath.Base(f.Path))
	}
	sort.Strings(paths)
	return paths
}

// TestSync_DeletionOnlyCycleRecordsAVersion pins #1018: under --track-deletes a
// cycle whose only change was a deletion recorded nothing, so restoring the
// latest version brought the deleted file back.
func TestSync_DeletionOnlyCycleRecordsAVersion(t *testing.T) {
	e := newUploadEmulator(t)
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test a\n", "b.txt": "cargoship-test b\n"})
	const prefix = "deletions"
	sync := func() {
		t.Helper()
		var out bytes.Buffer
		c := NewSyncCmd()
		c.SetArgs([]string{src, "s3://" + e.bucket + "/" + prefix, "--region", testRegion, "--quiet", "--track-deletes"})
		c.SetOut(&out)
		c.SetErr(&out)
		c.SilenceUsage = true
		require.NoError(t, c.Execute(), out.String())
	}

	sync()
	require.Len(t, deletionTestVersions(t, e, prefix), 1)
	require.NoError(t, os.Remove(filepath.Join(src, "b.txt")))

	sync()
	versions := deletionTestVersions(t, e, prefix)
	require.Len(t, versions, 2, "a deletion-only cycle must record a version")
	head := versions[1]
	assert.Empty(t, head.Files, "nothing was uploaded")
	require.Len(t, head.DeletedPaths, 1)
	assert.Equal(t, "b.txt", filepath.Base(head.DeletedPaths[0]))
	assert.Equal(t, versions[0].UploadID, head.PreviousManifestID)
	assert.Equal(t, 2, head.VersionOrdinal)
	root, err := manifest.DatasetIDOf(context.Background(), versions[0], nil)
	require.NoError(t, err)
	assert.Equal(t, root, head.DatasetID)
	assert.True(t, manifest.NewValidator(head).Validate().Valid, "the deletion-only manifest must validate")
	assert.Equal(t, []string{"a.txt"}, effectivePaths(t, e, prefix, head), "latest must not bring b.txt back")

	sync()
	assert.Len(t, deletionTestVersions(t, e, prefix), 2, "an unchanged tree after the deletion records nothing more")
}

// TestRunOneSync_DeletionOnlyCycleRecordsAVersion: the ghostship engine has the
// same gap, and its cache must then hold the dataset without the deleted file.
func TestRunOneSync_DeletionOnlyCycleRecordsAVersion(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	store, err := manifestcache.NewStore(t.TempDir())
	require.NoError(t, err)
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test a\n", "b.txt": "cargoship-test b\n"})
	abs, err := filepath.Abs(src)
	require.NoError(t, err)
	p := syncRunParams{s3Client: e.s3, bucket: e.bucket, prefix: "fleet/writers/w1", sourcePath: abs, region: testRegion,
		writerID: "w1", storageClass: "STANDARD", shardCount: 2, shardStrategy: "round-robin",
		trackDeletes: true, manifestCache: store}

	_, err = runOneSync(ctx, p)
	require.NoError(t, err)
	require.NoError(t, os.Remove(filepath.Join(src, "b.txt")))

	res, err := runOneSync(ctx, p)
	require.NoError(t, err)
	require.False(t, res.NoChanges)
	require.NotNil(t, res.Result)
	versions := deletionTestVersions(t, e, p.prefix)
	require.Len(t, versions, 2)
	assert.Equal(t, res.Result.UploadID, versions[1].UploadID)
	assert.Equal(t, []string{"a.txt"}, effectivePaths(t, e, p.prefix, versions[1]))

	cached, err := store.Load(cacheKeyFor(p), 0)
	require.NoError(t, err)
	require.Len(t, cached.Files, 1, "the cache must hold the dataset after the deletion")

	// A write-only agent diffs against the cache: it must see nothing left to do.
	delta, err := manifest.ComputeDelta(mustScan(t, abs), cached, &manifest.SyncOptions{TrackDeletes: true})
	require.NoError(t, err)
	assert.False(t, delta.HasChanges(), delta.SummaryString())
}

func mustScan(t *testing.T, dir string) []manifest.FileInfo {
	t.Helper()
	files, err := manifest.ScanLocalFiles(dir)
	require.NoError(t, err)
	return files
}
