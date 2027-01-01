//go:build integration

package cmd

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/manifestcache"
)

// futureFeature is a must-understand format feature no released cargoship knows.
const futureFeature = "cargoship-test-future-layout-1582"

// newerManifests are the ways a newer cargoship's manifest can be one this
// build doesn't read, and what the refusal says of each.
var newerManifests = []struct {
	name  string
	write func(raw map[string]any) map[string]any
	want  []string
}{
	{"it requires a format feature this cargoship doesn't know", func(raw map[string]any) map[string]any {
		return withAddedName(raw, "required_features", futureFeature)
	}, []string{"needs a newer cargoship", futureFeature}},
	{"it is a newer major format version", func(raw map[string]any) map[string]any {
		out := make(map[string]any, len(raw))
		for k, v := range raw {
			out[k] = v
		}
		out["version"] = "3.0"
		return out
	}, []string{"needs a newer cargoship", "manifest format version \"3.0\" is newer than this cargoship reads"}},
}

// rewriteCachedManifest rewrites the manifest in store's one entry with
// write, as a newer cargoship would write it. The entry's manifest_sha256 is
// recomputed, so the entry is intact and only what write changed can refuse
// it.
func rewriteCachedManifest(t *testing.T, store *manifestcache.Store, write func(map[string]any) map[string]any) {
	t.Helper()
	entries, err := filepath.Glob(filepath.Join(store.Dir(), "*.json"))
	require.NoError(t, err)
	require.Len(t, entries, 1)
	data, err := os.ReadFile(entries[0])
	require.NoError(t, err)
	var e map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(data, &e))
	var m map[string]any
	require.NoError(t, json.Unmarshal(e["manifest"], &m))
	raw, err := json.Marshal(write(m))
	require.NoError(t, err)
	sum := sha256.Sum256(raw)
	digest, err := json.Marshal(hex.EncodeToString(sum[:]))
	require.NoError(t, err)
	e["manifest"], e["manifest_sha256"] = raw, digest
	data, err = json.Marshal(e)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(entries[0], data, 0o600))
}

// syncTwice runs a first and a second sync of a two-file tree under prefix,
// and returns the tree, the parameters and the two versions' upload IDs.
func syncTwice(t *testing.T, e *uploadEmulator, p syncRunParams, wantSecond string) (string, syncRunParams, []string) {
	t.Helper()
	ctx := context.Background()
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 1582 a\n", "b.txt": "cargoship-test 1582 b\n"})
	abs, err := filepath.Abs(src)
	require.NoError(t, err)
	p.sourcePath = abs
	res, err := runOneSync(ctx, p)
	require.NoError(t, err)
	require.Equal(t, deltaSourceNone, res.DeltaSource)
	touchFile(t, src, "a.txt", "cargoship-test 1582 a, v2\n", time.Now().Add(-time.Hour))
	res, err = runOneSync(ctx, p)
	require.NoError(t, err)
	require.Equal(t, wantSecond, res.DeltaSource)
	vs := deletionTestVersions(t, e, p.prefix)
	require.Len(t, vs, 2)
	require.Equal(t, vs[0].DatasetID, vs[1].DatasetID)
	return src, p, []string{vs[0].UploadID, vs[1].UploadID}
}

// TestRunOneSync_DatasetFromANewerCargoship pins #1582: a dataset a newer
// cargoship wrote, with a must-understand format feature this one doesn't
// know (#1504) or in a newer major format version, is refused, not forked,
// after a downgrade.
//
// A writer that can read S3 reads the dataset's HEAD there, and refuses it as
// every reader does. A write-only writer (a fleet writer, #1024) can't read
// S3, so its cache entry is all it has; the entry was refused, so the cycle ran
// a full sync, and LoadIdentity refused the same entry, so that full sync
// started a NEW dataset beside the one the newer cargoship had been extending.
func TestRunOneSync_DatasetFromANewerCargoship(t *testing.T) {
	ctx := context.Background()
	base := syncRunParams{region: testRegion, writerID: "w1", storageClass: "STANDARD", shardCount: 2,
		shardStrategy: "round-robin", prefix: "fleet/writers/w1"}

	t.Run("a writer that reads S3 refuses the dataset's HEAD", func(t *testing.T) {
		e := newUploadEmulator(t)
		p := base
		p.s3Client, p.bucket = e.s3, e.bucket
		src, p, ids := syncTwice(t, e, p, deltaSourceS3)
		e.putRawManifest(t, p.prefix, ids[1], withAddedName(e.rawManifest(t, p.prefix, ids[1]), "required_features", futureFeature))

		touchFile(t, src, "b.txt", "cargoship-test 1582 b, v3\n", time.Now().Add(-30*time.Minute))
		_, err := runOneSync(ctx, p)
		require.Error(t, err, "a dataset this cargoship can't read must not be synced on")
		t.Log(err)
		assert.Contains(t, err.Error(), "needs a newer cargoship")
		assert.Contains(t, err.Error(), futureFeature)
		assert.Len(t, uploadIDs(e.keys(t, p.prefix), p.prefix), 2, "no version was added")
	})

	for _, newer := range newerManifests {
		t.Run("a write-only writer refuses its cache entry, and starts no dataset: "+newer.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			store, err := manifestcache.NewStore(t.TempDir())
			require.NoError(t, err)
			p := base
			p.s3Client, p.bucket, p.manifestCache = writeOnlyS3(e), e.bucket, store
			src, p, ids := syncTwice(t, e, p, deltaSourceCache)
			// The newer cargoship wrote both: the cache entry and the HEAD in S3.
			rewriteCachedManifest(t, store, newer.write)
			e.putRawManifest(t, p.prefix, ids[1], newer.write(e.rawManifest(t, p.prefix, ids[1])))

			touchFile(t, src, "b.txt", "cargoship-test 1582 b, v3\n", time.Now().Add(-30*time.Minute))
			res, err := runOneSync(ctx, p)
			if err == nil { // what it did instead
				first, ferr := manifest.DownloadFromS3(ctx, e.s3, e.bucket, p.prefix, ids[0])
				require.NoError(t, ferr)
				m, merr := manifest.DownloadFromS3(ctx, e.s3, e.bucket, p.prefix, res.Result.UploadID)
				require.NoError(t, merr)
				t.Logf("delta source %q, cache note %q; it uploaded %s, version %d of dataset %s (the dataset was %s), with %d files",
					res.DeltaSource, res.CacheNote, res.Result.UploadID, m.VersionOrdinal, m.DatasetID, first.DatasetID, len(m.Files))
			}
			require.Error(t, err, "a write-only writer whose cache a newer cargoship wrote must refuse, not start a new dataset")
			t.Log(err)
			for _, w := range newer.want {
				assert.Contains(t, err.Error(), w)
			}
			assert.Contains(t, err.Error(), "cache")
			assert.Len(t, uploadIDs(e.keys(t, p.prefix), p.prefix), 2, "no version, and no new dataset, was added")
		})
	}
}
