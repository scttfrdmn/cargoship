//go:build integration

package cmd

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/manifestcache"
)

// redate3053 stores upload id's manifest under prefix again with created_at
// at day, as a writer whose clock read day recorded it.
func (e *uploadEmulator) redate3053(t *testing.T, prefix, id, day string) {
	t.Helper()
	ctx := context.Background()
	m, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, id)
	require.NoError(t, err)
	m.CreatedAt, err = time.Parse(time.RFC3339, day)
	require.NoError(t, err)
	require.NoError(t, m.UploadToS3(ctx, e.s3, true))
}

// versions3053 is the versions under prefix, oldest first.
func versions3053(t *testing.T, e *uploadEmulator, prefix string) []*manifest.Manifest {
	t.Helper()
	vs := deletionTestVersions(t, e, prefix)
	sort.Slice(vs, func(i, j int) bool { return vs[i].VersionOrdinal < vs[j].VersionOrdinal })
	return vs
}

// TestSync_ForceRecordsTheTimeOfTheVersionItReplaced pins #3053's second
// item for sync: a full version (`sync --force`) recorded the version it
// replaced, and a read by date counted it from that version's time only
// while that version was stored. Written by a writer whose clock was
// behind, it counted from its own time again once the version was deleted
// or pruned. It now records that time as not_before when it is later than
// its own: the newest of the line it replaced, here v1's, through v2.
func TestSync_ForceRecordsTheTimeOfTheVersionItReplaced(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "nb3053"
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 3053 a\n"})
	require.NoError(t, e.sync(t, src, prefix))
	touchFile(t, src, "a.txt", "cargoship-test 3053 a, v2\n", time.Now().Add(-time.Hour))
	require.NoError(t, e.sync(t, src, prefix))
	vs := versions3053(t, e, prefix)
	require.Len(t, vs, 2)
	e.redate3053(t, prefix, vs[0].UploadID, "2099-01-02T00:00:00Z")
	e.redate3053(t, prefix, vs[1].UploadID, "2099-01-01T00:00:00Z")

	require.NoError(t, e.sync(t, src, prefix, "--force"))
	vs = versions3053(t, e, prefix)
	require.Len(t, vs, 3)
	full := vs[2]
	require.Equal(t, vs[1].UploadID, full.ReplacesManifestID)
	assert.Equal(t, "2099-01-02T00:00:00Z", full.NotBefore.UTC().Format(time.RFC3339),
		"the time a read counts v2 from, v1's, through v2")
	assert.True(t, full.CreatedAt.Before(full.NotBefore), "its own time is kept")

	srcB := writeSourceTree(t, map[string]string{"b.txt": "cargoship-test 3053 b\n"})
	require.NoError(t, e.sync(t, srcB, "nb3053b"))
	require.NoError(t, e.sync(t, srcB, "nb3053b", "--force"))
	vs = versions3053(t, e, "nb3053b")
	require.Len(t, vs, 2)
	assert.True(t, vs[1].NotBefore.IsZero(), "none when the version replaced is earlier than its own time")
}

// editCacheEntry3053 rewrites store's one entry with edit, and backdates it
// past its trust window, so the next cycle uploads a full version in place
// of its version (#1454).
func editCacheEntry3053(t *testing.T, store *manifestcache.Store, edit func(t *testing.T, e map[string]json.RawMessage)) {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join(store.Dir(), "*.json"))
	require.NoError(t, err)
	require.Len(t, paths, 1)
	raw, err := os.ReadFile(paths[0])
	require.NoError(t, err)
	var e map[string]json.RawMessage // RawMessage keeps the manifest's bytes, and so its digest
	require.NoError(t, json.Unmarshal(raw, &e))
	edit(t, e)
	e["cached_at"], err = json.Marshal(time.Now().UTC().Add(-manifestcache.DefaultMaxAge - 24*time.Hour))
	require.NoError(t, err)
	raw, err = json.Marshal(e)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(paths[0], raw, 0o600))
}

// TestRunOneSync_AFullVersionRecordsTheTimeOfTheOneItReplaced pins #3053's
// second item for a fleet writer that can't read its manifests. Once its
// manifest cache entry expires, it stores a full version in place of the
// version the entry names, as its last, and records that it replaced it.
// It now records the time a read by date counts that version from as
// not_before, from the entry, when that is later than its own. An entry
// written before v0.57.0 records none, so the cycle records the version's
// own time, a lower bound, and says so in its note.
func TestRunOneSync_AFullVersionRecordsTheTimeOfTheOneItReplaced(t *testing.T) {
	for _, tc := range []struct {
		name       string
		edit       func(t *testing.T, e map[string]json.RawMessage)
		want       string
		lowerBound bool
	}{
		{name: "the entry records the time", want: "2099-01-02T00:00:00Z",
			edit: func(t *testing.T, e map[string]json.RawMessage) {
				require.Contains(t, e, "effective_at", "the entry records it")
				e["effective_at"] = json.RawMessage(`"2099-01-02T00:00:00Z"`)
			}},
		{name: "an entry written before v0.57.0", want: "2099-01-01T00:00:00Z", lowerBound: true,
			edit: func(t *testing.T, e map[string]json.RawMessage) {
				delete(e, "effective_at")
				var m manifest.Manifest
				require.NoError(t, json.Unmarshal(e["manifest"], &m))
				m.CreatedAt = time.Date(2099, 1, 1, 0, 0, 0, 0, time.UTC)
				raw, err := json.Marshal(&m)
				require.NoError(t, err)
				sum := sha256.Sum256(raw)
				e["manifest"] = raw
				e["manifest_sha256"], err = json.Marshal(hex.EncodeToString(sum[:]))
				require.NoError(t, err)
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			ctx := context.Background()
			store, err := manifestcache.NewStore(t.TempDir())
			require.NoError(t, err)
			src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 3053 a\n", "b.txt": "cargoship-test 3053 b\n"})
			abs, err := filepath.Abs(src)
			require.NoError(t, err)
			p := syncRunParams{
				s3Client: writeOnlyS3(e), bucket: e.bucket, prefix: "fleet/writers/w1", sourcePath: abs, region: testRegion,
				writerID: "w1", storageClass: "STANDARD", shardCount: 2, shardStrategy: "round-robin",
				manifestCache: store,
			}
			_, err = runOneSync(ctx, p)
			require.NoError(t, err)
			touchFile(t, src, "a.txt", "cargoship-test 3053 a, v2\n", time.Now().Add(-time.Hour))
			res, err := runOneSync(ctx, p)
			require.NoError(t, err)
			require.Equal(t, deltaSourceCache, res.DeltaSource)

			editCacheEntry3053(t, store, tc.edit)
			touchFile(t, src, "b.txt", "cargoship-test 3053 b, v3\n", time.Now().Add(-30*time.Minute))
			res, err = runOneSync(ctx, p)
			require.NoError(t, err)
			require.Equal(t, deltaSourceNone, res.DeltaSource, "a full version")
			vs := versions3053(t, e, p.prefix)
			require.Len(t, vs, 3)
			full := vs[2]
			require.Equal(t, vs[1].UploadID, full.ReplacesManifestID)
			assert.Equal(t, tc.want, full.NotBefore.UTC().Format(time.RFC3339))
			t.Log(res.ParentNote)
			if tc.lowerBound {
				assert.Contains(t, res.ParentNote, "a lower bound")
				assert.Contains(t, res.ParentNote, vs[1].UploadID)
			} else {
				assert.NotContains(t, res.ParentNote, "lower bound")
			}
			_, rec, err := store.LoadRecorded(cacheKeyFor(p), 0)
			require.NoError(t, err)
			assert.Equal(t, tc.want, rec.EffectiveAt.Format(time.RFC3339), "the full version's entry records its time")
		})
	}
}

// TestUpload_AFullVersionRecordsTheTimeOfTheOneItReplaced pins #3053's
// second item for `upload --incremental`: in place of a chain with a version
// held rooted it stores a full version, which records it replaced
// --prev-manifest's version (#2141). It now records that version's time as
// not_before too, when it is later than its own.
func TestUpload_AFullVersionRecordsTheTimeOfTheOneItReplaced(t *testing.T) {
	e := newVersionedUploadEmulator(t)
	const prefix = "x"
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 3053 a\n"})
	out, err := e.upload(t, src, prefix)
	require.NoError(t, err, out)
	v1 := e.newUploadID(t, prefix)
	e.redate3053(t, prefix, v1, "2099-01-01T00:00:00Z")
	e.rootUpload(t, prefix, v1)
	touchFile(t, src, "a.txt", "cargoship-test 3053 a, changed\n", time.Now().Add(-time.Hour))

	out, err = e.upload(t, src, prefix, "--incremental", "--prev-manifest", e.prevManifestFile(t, prefix, v1))
	require.NoError(t, err, out)
	v2 := e.newUploadID(t, prefix, v1)
	m2 := e.requireStandalone2141(t, prefix, v2, v1)
	require.Equal(t, v1, m2.ReplacesManifestID)
	assert.Equal(t, "2099-01-01T00:00:00Z", m2.NotBefore.UTC().Format(time.RFC3339))
}

// TestUpload_AFullVersionRecordsTheStoredVersionsTime pins the #3089
// review, round 1, finding 2: upload took the time from --prev-manifest's
// file, which may be older than the version stored, as a prune stamps it.
// It now reads the stored version's manifest and counts from that.
func TestUpload_AFullVersionRecordsTheStoredVersionsTime(t *testing.T) {
	e := newVersionedUploadEmulator(t)
	ctx := context.Background()
	const prefix = "x"
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 3089 a\n"})
	out, err := e.upload(t, src, prefix)
	require.NoError(t, err, out)
	v1 := e.newUploadID(t, prefix)
	e.redate3053(t, prefix, v1, "2099-01-01T00:00:00Z")
	e.rootUpload(t, prefix, v1)
	given := e.prevManifestFile(t, prefix, v1) // the file, as it was before the stamp
	stored, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, v1)
	require.NoError(t, err)
	stored.NotBefore = time.Date(2099, 3, 1, 0, 0, 0, 0, time.UTC) // as a prune stamps it since
	require.NoError(t, stored.UploadToS3(ctx, e.s3, true))
	again, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, v1)
	require.NoError(t, err)
	require.Equal(t, stored.NotBefore, again.NotBefore.UTC(), "the stored version records the stamp")
	touchFile(t, src, "a.txt", "cargoship-test 3089 a, changed\n", time.Now().Add(-time.Hour))

	out, err = e.upload(t, src, prefix, "--incremental", "--prev-manifest", given)
	require.NoError(t, err, out)
	v2 := e.newUploadID(t, prefix, v1)
	m2 := e.requireStandalone2141(t, prefix, v2, v1)
	assert.Equal(t, "2099-03-01T00:00:00Z", m2.NotBefore.UTC().Format(time.RFC3339), "the stored version's time")
}

// TestRunOneSync_AnEntryFromBeforeRecordsTheTimeTheCycleListed pins the
// #3089 review, round 1, finding 3: a cache entry written before v0.57.0
// records no effective_at, so the entry of each version after it recorded
// none either, though a writer that reads its manifests listed them, and
// knew it. Such a writer that later lost its read access then recorded only
// a lower bound. The cycle that listed them now records it.
func TestRunOneSync_AnEntryFromBeforeRecordsTheTimeTheCycleListed(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	store, err := manifestcache.NewStore(t.TempDir())
	require.NoError(t, err)
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 3089 a\n"})
	abs, err := filepath.Abs(src)
	require.NoError(t, err)
	p := syncRunParams{
		s3Client: e.s3, bucket: e.bucket, prefix: "fleet/writers/w1", sourcePath: abs, region: testRegion,
		writerID: "w1", storageClass: "STANDARD", shardCount: 2, shardStrategy: "round-robin",
		manifestCache: store,
	}
	_, err = runOneSync(ctx, p)
	require.NoError(t, err)
	paths, err := filepath.Glob(filepath.Join(store.Dir(), "*.json"))
	require.NoError(t, err)
	require.Len(t, paths, 1)
	raw, err := os.ReadFile(paths[0])
	require.NoError(t, err)
	var entry map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(raw, &entry))
	delete(entry, "effective_at") // as v0.56.0 wrote it
	raw, err = json.Marshal(entry)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(paths[0], raw, 0o600))

	touchFile(t, src, "a.txt", "cargoship-test 3089 a, v2\n", time.Now().Add(-time.Hour))
	res, err := runOneSync(ctx, p)
	require.NoError(t, err)
	t.Log(res.DeltaSource)
	vs := versions3053(t, e, p.prefix)
	require.Len(t, vs, 2)
	require.Equal(t, vs[0].UploadID, vs[1].PreviousManifestID, "v2 builds on v1")
	_, rec, err := store.LoadRecorded(cacheKeyFor(p), 0)
	require.NoError(t, err)
	assert.Equal(t, vs[1].NewestCreatedAt().UTC().Format(time.RFC3339Nano), rec.EffectiveAt.Format(time.RFC3339Nano),
		"v2's entry records the time the cycle listed")
}
