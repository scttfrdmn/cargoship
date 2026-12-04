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

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// prevManifestFile writes upload id's manifest under prefix to a file, for
// --prev-manifest.
func (e *uploadEmulator) prevManifestFile(t *testing.T, prefix, id string) string {
	t.Helper()
	m, err := manifest.DownloadFromS3(context.Background(), e.s3, e.bucket, prefix, id)
	require.NoError(t, err)
	data, err := m.ToJSON()
	require.NoError(t, err)
	p := filepath.Join(t.TempDir(), id+".json")
	require.NoError(t, os.WriteFile(p, data, 0o600))
	return p
}

// newUploadID returns the one upload ID under prefix that is none of known.
func (e *uploadEmulator) newUploadID(t *testing.T, prefix string, known ...string) string {
	t.Helper()
	var found []string
	for _, id := range uploadIDs(e.keys(t, prefix), prefix) {
		isKnown := false
		for _, k := range known {
			isKnown = isKnown || id == k
		}
		if !isKnown {
			found = append(found, id)
		}
	}
	require.Len(t, found, 1, "want one new upload under %s", prefix)
	return found[0]
}

// TestUpload_IncrementalOnAnOlderVersionIsNumberedFromHead pins #1562's first
// defect: `upload --incremental --prev-manifest` with an older version of the
// dataset numbered the new version as that version's number plus one, so the
// dataset held two versions with one number, a fork. It is numbered from the
// dataset's HEAD, as sync numbers its versions (#1453), still builds on the
// version named, and says so.
func TestUpload_IncrementalOnAnOlderVersionIsNumberedFromHead(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 1562 a\n", "b.txt": "cargoship-test 1562 b\n"})
	const prefix = "incr-head-1562"

	_, err := e.upload(t, src, prefix)
	require.NoError(t, err)
	v1 := e.newUploadID(t, prefix)
	prev1 := e.prevManifestFile(t, prefix, v1)

	touchFile(t, src, "a.txt", "cargoship-test 1562 a, version two\n", time.Now().Add(-time.Hour))
	_, err = e.upload(t, src, prefix, "--incremental", "--prev-manifest", prev1)
	require.NoError(t, err)
	v2 := e.newUploadID(t, prefix, v1)

	// Again on version 1, not on HEAD (version 2).
	touchFile(t, src, "b.txt", "cargoship-test 1562 b, version three\n", time.Now().Add(-30*time.Minute))
	out, err := e.upload(t, src, prefix, "--incremental", "--prev-manifest", prev1)
	require.NoError(t, err, out)
	v3 := e.newUploadID(t, prefix, v1, v2)

	first, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, v1)
	require.NoError(t, err)
	m, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, v3)
	require.NoError(t, err)
	assert.Equal(t, first.DatasetID, m.DatasetID, "the new version stays in the dataset")
	assert.Equal(t, 3, m.VersionOrdinal, "numbered after HEAD, version 2, not after version 1")
	assert.Equal(t, v1, m.PreviousManifestID, "it builds on the version --prev-manifest names")
	assert.Contains(t, out, "--prev-manifest is version 1", "the upload says it builds on an older version")
}

// TestUpload_IncrementalRefusesWhenItsParentChangesMidUpload pins #1562's
// second defect, #1506 for upload: nothing leases the version an
// `upload --incremental` builds on, and upload never looked at it again before
// writing its own manifest. A delete or prune of it while the upload ran left a
// new version chained to a manifest that is gone. The parent is now checked
// again just before the new manifest is written, as sync does (#1547).
func TestUpload_IncrementalRefusesWhenItsParentChangesMidUpload(t *testing.T) {
	for _, c := range parentChanges {
		t.Run(c.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 1562 a\n", "sub/b.txt": "cargoship-test 1562 b\n"})
			const prefix = "incr-race-1562"
			_, err := e.upload(t, src, prefix)
			require.NoError(t, err)
			root := e.newUploadID(t, prefix)
			// The parent is version 2, so a prune that compacts it rewrites it.
			touchFile(t, src, "a.txt", "cargoship-test 1562 a, version two\n", time.Now().Add(-time.Hour))
			_, err = e.upload(t, src, prefix, "--incremental", "--prev-manifest", e.prevManifestFile(t, prefix, root))
			require.NoError(t, err)
			parent := e.newUploadID(t, prefix, root)
			prev := e.prevManifestFile(t, prefix, parent)

			race := newParentRace(t, e, firstDataWrite(prefix, root, parent), c.act(t, e, prefix, parent))
			t.Setenv("AWS_ENDPOINT_URL", race.url)
			// upload caches its S3 client per bucket; the cached one skips the proxy.
			cargoconfig.ClearGlobalCache()
			t.Cleanup(cargoconfig.ClearGlobalCache)
			touchFile(t, src, "sub/b.txt", "cargoship-test 1562 b, version three\n", time.Now().Add(-30*time.Minute))
			out, err := e.upload(t, src, prefix, "--incremental", "--prev-manifest", prev)
			require.True(t, race.fired, "the upload never stored a data object: %v\n%s", err, out)
			require.NoError(t, race.actErr)

			require.Error(t, err, "an upload whose parent changed while it ran must not record a version on it: %s", out)
			t.Log(err)
			assert.Contains(t, err.Error(), parent, "the error must name the parent")
			assert.Contains(t, err.Error(), "--prev-manifest")
			assert.NotContains(t, out+err.Error(), "sync", "the refusal is said of upload")
			assertNoNewVersion(t, e, prefix, root, parent)
		})
	}
}
