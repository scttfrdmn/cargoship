//go:build integration

package cmd

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/encryption"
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

// TestUpload_AFullVersionOfAVersionItCantReadRecordsALowerBound pins the
// #3089 review, round 3, finding 2: round 1 refused the upload when S3
// denied the read of --prev-manifest's stored manifest, as it denies a
// write-only role's, though v0.56.0 stored that full version. It is stored
// again, recording the local file's time, a lower bound, which it says.
func TestUpload_AFullVersionOfAVersionItCantReadRecordsALowerBound(t *testing.T) {
	e := newVersionedUploadEmulator(t)
	const prefix = "x"
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 3089 a\n"})
	out, err := e.upload(t, src, prefix)
	require.NoError(t, err, out)
	v1 := e.newUploadID(t, prefix)
	e.redate3053(t, prefix, v1, "2099-01-01T00:00:00Z")
	e.rootUpload(t, prefix, v1)
	given := e.prevManifestFile(t, prefix, v1)
	touchFile(t, src, "a.txt", "cargoship-test 3089 a, changed\n", time.Now().Add(-time.Hour))
	denied := &raceStep{every: true, match: func(r *http.Request) bool {
		return (r.Method == http.MethodGet || r.Method == http.MethodHead) && strings.Contains(r.URL.Path, "/uploads/"+v1+"/")
	}, status: http.StatusForbidden}
	raceProxy(t, denied)
	// upload caches its S3 client per bucket; the cached one skips the proxy.
	cargoconfig.ClearGlobalCache()
	t.Cleanup(cargoconfig.ClearGlobalCache)

	out, err = e.upload(t, src, prefix, "--incremental", "--prev-manifest", given)
	denied.off.Store(true)
	require.NoError(t, err, out)
	t.Log(out)
	assert.Contains(t, out, "a lower bound")
	assert.Contains(t, out, "S3 or KMS refused the read of its stored manifest")
	assert.Contains(t, out, "grant s3:GetObject and s3:ListBucket")
	v2 := e.newUploadID(t, prefix, v1)
	m2 := e.requireStandalone2141(t, prefix, v2, v1)
	assert.Equal(t, "2099-01-01T00:00:00Z", m2.NotBefore.UTC().Format(time.RFC3339), "the local file's time")
}

// TestUpload_AFullVersionWithoutListBucketRecordsALowerBound pins the #3089
// review, rounds 4 and 5: S3 answers a role without s3:ListBucket 403 for a
// key that doesn't exist, the encrypted names of a plaintext manifest
// included. Round 4 read past such a refusal, which let a planted plaintext
// manifest stand in for an encrypted one the role may not read. The read
// stops at the first refusal again, as every manifest read does, and the
// full version records the file's time, a lower bound, which it says,
// naming the permission that records the exact time.
func TestUpload_AFullVersionWithoutListBucketRecordsALowerBound(t *testing.T) {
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
	m1, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, v1)
	require.NoError(t, err)
	m1.NotBefore = time.Date(2099, 3, 1, 0, 0, 0, 0, time.UTC) // as a prune stamps it since
	require.NoError(t, m1.UploadToS3(ctx, e.s3, true))
	e.rootManifest2141(t, prefix, v1) // stored only where a release before v0.44.0 stored it
	touchFile(t, src, "a.txt", "cargoship-test 3089 a, changed\n", time.Now().Add(-time.Hour))
	noList := &raceStep{every: true, match: func(*http.Request) bool { return true },
		serve: func(w http.ResponseWriter, r *http.Request, next http.Handler) {
			if r.Method == http.MethodGet && r.URL.Query().Has("list-type") {
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><Error><Code>AccessDenied</Code>` +
					`<Message>cargoship-test no s3:ListBucket</Message></Error>`))
				return
			}
			rec := httptest.NewRecorder()
			next.ServeHTTP(rec, r)
			if rec.Code == http.StatusNotFound { // as S3 answers a role without s3:ListBucket
				w.Header().Set("Content-Type", "application/xml")
				w.WriteHeader(http.StatusForbidden)
				if r.Method != http.MethodHead {
					_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><Error><Code>AccessDenied</Code>` +
						`<Message>cargoship-test a missing key</Message></Error>`))
				}
				return
			}
			maps.Copy(w.Header(), rec.Header())
			w.WriteHeader(rec.Code)
			_, _ = w.Write(rec.Body.Bytes())
		}}
	raceProxy(t, noList)
	// upload caches its S3 client per bucket; the cached one skips the proxy.
	cargoconfig.ClearGlobalCache()
	t.Cleanup(cargoconfig.ClearGlobalCache)

	out, err = e.upload(t, src, prefix, "--incremental", "--prev-manifest", given)
	noList.off.Store(true)
	require.NoError(t, err, out)
	t.Log(out)
	assert.Contains(t, out, "a lower bound")
	assert.Contains(t, out, "S3 or KMS refused the read of its stored manifest")
	assert.Contains(t, out, "s3:ListBucket")
	v2 := e.newUploadID(t, prefix, v1)
	m2 := e.requireStandalone2141(t, prefix, v2, v1)
	assert.Equal(t, "2099-01-01T00:00:00Z", m2.NotBefore.UTC().Format(time.RFC3339), "the local file's time")
}

// plant3089 stores m as a plaintext manifest at s3key, as one planted
// beside the manifest a role may not read.
func (e *uploadEmulator) plant3089(t *testing.T, m *manifest.Manifest, s3key string) {
	t.Helper()
	data, err := m.ToJSON()
	require.NoError(t, err)
	_, err = e.s3.PutObject(context.Background(), &s3.PutObjectInput{Bucket: aws.String(e.bucket),
		Key: aws.String(s3key), Body: bytes.NewReader(data)})
	require.NoError(t, err)
}

// refuse3089 has S3 refuse each GET of the object at a key that ends in
// suffix, as it refuses an encrypted manifest to a role without kms:Decrypt
// on its key, or an SSE-KMS one (#1937), until the test ends.
func refuse3089(t *testing.T, suffix string) {
	t.Helper()
	refused := &raceStep{every: true, match: func(r *http.Request) bool {
		return r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/"+suffix)
	}, status: http.StatusForbidden}
	raceProxy(t, refused)
	t.Cleanup(func() { refused.off.Store(true) })
	// upload caches its S3 client per bucket; the cached one skips the proxy.
	cargoconfig.ClearGlobalCache()
	t.Cleanup(cargoconfig.ClearGlobalCache)
}

// TestUpload_AFullVersionNeverReadsAManifestPlantedBesideARefusedOne pins
// the #3089 review, round 5: round 4 read past S3's refusal of a version's
// encrypted manifest to a plaintext one beside it, which a writer with
// s3:PutObject may have planted, and recorded the later time it records,
// which moves what `restore --as-of` reads. --prev-manifest's copy records
// no encryption, so the check of a sealed copy against a plaintext one
// doesn't catch it. The read stops at the refusal, and the full version
// records the file's time, a lower bound, which it says.
func TestUpload_AFullVersionNeverReadsAManifestPlantedBesideARefusedOne(t *testing.T) {
	e := newVersionedUploadEmulator(t)
	ctx := context.Background()
	const prefix = "x"
	key := e.newKey(t)
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 3089 a\n"})
	out, err := e.upload(t, src, prefix, "--kms-key-id", key, "--encrypt-manifest")
	require.NoError(t, err, out)
	v1 := e.newUploadID(t, prefix)
	m1, at, err := manifest.DownloadFromS3WithOptions(ctx, e.s3, e.kms, e.bucket, prefix, v1, manifest.DownloadOptions{})
	require.NoError(t, err)
	require.True(t, at.Encrypted)
	own := prefix + "/uploads/" + v1 + "/"
	for _, k := range e.dataObjectsOf(t, prefix, v1) {
		e.rootObject(t, k)
	}
	root := func(k string) string {
		if strings.HasPrefix(k, own) {
			return "/" + k
		}
		return k
	}
	for i := range m1.Files {
		m1.Files[i].S3Key = root(m1.Files[i].S3Key)
	}
	for i := range m1.Chunks {
		m1.Chunks[i].S3Key = root(m1.Chunks[i].S3Key)
	}
	m1.Prefix = "/" + prefix
	m1.CreatedAt = time.Date(2099, 1, 1, 0, 0, 0, 0, time.UTC)
	e.seal3089(t, m1, key, at.Key)
	local := *m1
	local.Encryption = nil // the file records no encryption
	data, err := local.ToJSON()
	require.NoError(t, err)
	given := filepath.Join(t.TempDir(), v1+".json")
	require.NoError(t, os.WriteFile(given, data, 0o600))
	planted := local
	planted.NotBefore = time.Date(2099, 9, 9, 0, 0, 0, 0, time.UTC)
	e.plant3089(t, &planted, manifest.UploadKey(prefix, v1, manifest.ManifestFileName))
	touchFile(t, src, "a.txt", "cargoship-test 3089 a, changed\n", time.Now().Add(-time.Hour))
	refuse3089(t, at.Key)

	out, err = e.upload(t, src, prefix, "--incremental", "--prev-manifest", given, "--kms-key-id", key,
		"--encrypt-manifest")
	require.NoError(t, err, out)
	t.Log(out)
	assert.Contains(t, out, "a lower bound")
	assert.Contains(t, out, "S3 or KMS refused the read of its stored manifest")
	assert.Contains(t, out, "kms:Decrypt")
	v2 := e.newUploadID(t, prefix, v1)
	m2, err := manifest.DownloadFromS3WithDecryption(ctx, e.s3, e.kms, e.bucket, prefix, v2)
	require.NoError(t, err)
	require.Equal(t, v1, m2.ReplacesManifestID)
	assert.Equal(t, "2099-01-01T00:00:00Z", m2.NotBefore.UTC().Format(time.RFC3339),
		"the local file's time, never the planted one")
}

// TestUpload_AFullVersionNeverReadsAnAncestorPlantedBesideARefusedOne pins
// the #3089 review, round 5, for a version further along the line: v1, a
// full version, replaced v0, whose manifest S3 refuses, as it refuses an
// SSE-KMS one to a role without kms:Decrypt on its key (#1937). Round 4
// read past the refusal to a plaintext one planted beside it. The read of
// the line stops at the refusal, and the full version records the time of
// the versions read, a lower bound, which it says.
func TestUpload_AFullVersionNeverReadsAnAncestorPlantedBesideARefusedOne(t *testing.T) {
	e := newVersionedUploadEmulator(t)
	ctx := context.Background()
	const prefix = "x"
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 3089 a\n"})
	out, err := e.upload(t, src, prefix)
	require.NoError(t, err, out)
	v0 := e.newUploadID(t, prefix)
	e.rootUpload(t, prefix, v0)
	touchFile(t, src, "a.txt", "cargoship-test 3089 a, changed\n", time.Now().Add(-2*time.Hour))
	out, err = e.upload(t, src, prefix, "--incremental", "--prev-manifest", e.prevManifestFile(t, prefix, v0))
	require.NoError(t, err, out)
	v1 := e.newUploadID(t, prefix, v0)
	m1 := e.requireStandalone2141(t, prefix, v1, v0)
	require.Equal(t, v0, m1.ReplacesManifestID, "v1 continues v0")
	e.rootUpload(t, prefix, v1)
	given := e.prevManifestFile(t, prefix, v1)
	planted, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, v0)
	require.NoError(t, err)
	planted.NotBefore = time.Date(2099, 9, 9, 0, 0, 0, 0, time.UTC)
	e.plant3089(t, planted, manifest.UploadKey(prefix, v0, manifest.ManifestFileName))
	touchFile(t, src, "a.txt", "cargoship-test 3089 a, changed again\n", time.Now().Add(-time.Hour))
	refuse3089(t, manifest.UploadKey(prefix, v0, manifest.ManifestFileNameGZ))

	out, err = e.upload(t, src, prefix, "--incremental", "--prev-manifest", given)
	require.NoError(t, err, out)
	t.Log(out)
	assert.Contains(t, out, "a lower bound")
	assert.Contains(t, out, "not all of them could be read")
	assert.Contains(t, out, "s3:ListBucket")
	v2 := e.newUploadID(t, prefix, v0, v1)
	m2 := e.requireStandalone2141(t, prefix, v2, v1)
	assert.True(t, m2.NotBefore.IsZero(), "the time of the versions read, never the planted one: %s", m2.NotBefore)
}

// TestUpload_AFullVersionRecordsTheTimeOfAnEncryptedVersion pins the #3089
// review, round 3, finding 3: the read of --prev-manifest's stored version
// is chosen by what the stored version is, not by what the local file
// records of its encryption. v1 is stored encrypted, held rooted and
// stamped, and the file records no encryption.
func TestUpload_AFullVersionRecordsTheTimeOfAnEncryptedVersion(t *testing.T) {
	e := newVersionedUploadEmulator(t)
	ctx := context.Background()
	const prefix = "x"
	key := e.newKey(t)
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 3089 a\n"})
	out, err := e.upload(t, src, prefix, "--kms-key-id", key, "--encrypt-manifest")
	require.NoError(t, err, out)
	v1 := e.newUploadID(t, prefix)
	m1, at, err := manifest.DownloadFromS3WithOptions(ctx, e.s3, e.kms, e.bucket, prefix, v1, manifest.DownloadOptions{})
	require.NoError(t, err)
	require.True(t, at.Encrypted)

	own := prefix + "/uploads/" + v1 + "/"
	for _, k := range e.dataObjectsOf(t, prefix, v1) {
		e.rootObject(t, k)
	}
	root := func(k string) string {
		if strings.HasPrefix(k, own) {
			return "/" + k
		}
		return k
	}
	for i := range m1.Files {
		m1.Files[i].S3Key = root(m1.Files[i].S3Key)
	}
	for i := range m1.Chunks {
		m1.Chunks[i].S3Key = root(m1.Chunks[i].S3Key)
	}
	m1.Prefix = "/" + prefix
	m1.CreatedAt = time.Date(2099, 1, 1, 0, 0, 0, 0, time.UTC)
	local := *m1
	local.Encryption = nil // the file records no encryption
	data, err := local.ToJSON()
	require.NoError(t, err)
	given := filepath.Join(t.TempDir(), v1+".json")
	require.NoError(t, os.WriteFile(given, data, 0o600))
	m1.NotBefore = time.Date(2099, 3, 1, 0, 0, 0, 0, time.UTC) // as a prune stamps it since
	e.seal3089(t, m1, key, at.Key)
	touchFile(t, src, "a.txt", "cargoship-test 3089 a, changed\n", time.Now().Add(-time.Hour))

	out, err = e.upload(t, src, prefix, "--incremental", "--prev-manifest", given, "--kms-key-id", key,
		"--encrypt-manifest")
	require.NoError(t, err, out)
	t.Log(out)
	v2 := e.newUploadID(t, prefix, v1)
	m2, err := manifest.DownloadFromS3WithDecryption(ctx, e.s3, e.kms, e.bucket, prefix, v2)
	require.NoError(t, err)
	require.Equal(t, v1, m2.ReplacesManifestID)
	assert.Equal(t, "2099-03-01T00:00:00Z", m2.NotBefore.UTC().Format(time.RFC3339), "the stored version's time")
}

// seal3089 stores m, encrypted with key, at s3key, as --encrypt-manifest
// stores it.
func (e *uploadEmulator) seal3089(t *testing.T, m *manifest.Manifest, key, s3key string) {
	t.Helper()
	ctx := context.Background()
	plain, err := m.ToJSON()
	require.NoError(t, err)
	sealed, err := encryption.NewKMSEncryptor(e.kms, key).EncryptManifest(ctx, plain,
		encryption.ManifestIdentity{UploadID: m.UploadID})
	require.NoError(t, err)
	body, err := json.Marshal(sealed)
	require.NoError(t, err)
	if strings.HasSuffix(s3key, ".gz") {
		var b bytes.Buffer
		zw := gzip.NewWriter(&b)
		_, err = zw.Write(body)
		require.NoError(t, err)
		require.NoError(t, zw.Close())
		body = b.Bytes()
	}
	_, err = e.s3.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(s3key),
		Body: bytes.NewReader(body)})
	require.NoError(t, err)
}
