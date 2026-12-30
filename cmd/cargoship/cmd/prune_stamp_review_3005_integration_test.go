//go:build integration

package cmd

import (
	"bytes"
	"compress/gzip"
	"context"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// stamp3005 is the time asOfFullChain3005's v4 and v5 count from: v3's,
// the version v4 records it replaced.
const stamp3005 = "2026-03-11T00:30:00Z"

// gunzip3005 is data uncompressed.
func gunzip3005(t *testing.T, data []byte) []byte {
	t.Helper()
	zr, err := gzip.NewReader(bytes.NewReader(data))
	require.NoError(t, err)
	out, err := io.ReadAll(zr)
	require.NoError(t, err)
	return out
}

// putManifestJSON3005 stores plain, a manifest's JSON, compressed, as upload
// id's manifest under prefix, as a release stores it.
func (e *uploadEmulator) putManifestJSON3005(t *testing.T, prefix, id string, plain []byte) {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	_, err := zw.Write(plain)
	require.NoError(t, err)
	require.NoError(t, zw.Close())
	_, err = e.s3.PutObject(context.Background(), &s3.PutObjectInput{Bucket: aws.String(e.bucket),
		Key:  aws.String(manifest.UploadKey(prefix, id, manifest.ManifestFileNameGZ)),
		Body: bytes.NewReader(buf.Bytes()), ContentType: aws.String("application/json"),
		ContentEncoding: aws.String("gzip")})
	require.NoError(t, err)
}

// TestPrune_StampsAVersionUnderObjectLock pins the #3035 review, 1. Object
// Lock, a legal hold or retention, keeps each stored version of an object
// as it is, and a PUT stores a new version (an Object Lock bucket is
// versioned), as a compaction in the same prune stores over a manifest
// under retention. Prune refused a stamp under either, a dataset v0.56.0
// pruned. Now a stamp is stored as a compaction is, under a hold or
// retention too. (Substrate doesn't model per-object Object Lock, so a
// proxy adds its headers to each HEAD of the two kept versions' manifests.)
func TestPrune_StampsAVersionUnderObjectLock(t *testing.T) {
	e := newUploadEmulator(t)
	until := time.Now().Add(240 * time.Hour).UTC().Format(time.RFC3339)
	for _, tc := range []struct {
		name string
		set  map[string]string
	}{
		{"a legal hold", map[string]string{"x-amz-object-lock-legal-hold": "ON"}},
		{"retention", map[string]string{"x-amz-object-lock-mode": "COMPLIANCE",
			"x-amz-object-lock-retain-until-date": until}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prefix := "prune-3005-locked-" + strings.ReplaceAll(tc.name, " ", "-")
			ids, dataset := e.asOfFullChain3005(t, prefix)
			v4, v5 := ids[3], ids[4]
			locked := &raceStep{every: true,
				match: func(r *http.Request) bool { return isManifestHead(v4)(r) || isManifestHead(v5)(r) },
				serve: func(w http.ResponseWriter, r *http.Request, next http.Handler) {
					rec := httptest.NewRecorder()
					next.ServeHTTP(rec, r)
					maps.Copy(w.Header(), rec.Header())
					for k, v := range tc.set {
						w.Header().Set(k, v)
					}
					w.WriteHeader(rec.Code)
					_, _ = w.Write(rec.Body.Bytes())
				}}
			raceProxy(t, locked)

			stdout, stderr, err := e.pruneSplit(t, prefix, dataset, 2, "--dry-run")
			require.NoError(t, err, "%s\n%s", stdout, stderr)
			assert.Contains(t, stdout, "  Stamp: upload "+v4+" is stored again recording that --as-of counts it from "+stamp3005)

			out, err := e.pruneKeeping(t, prefix, dataset, 2)
			require.NoError(t, err, out)
			assert.Contains(t, out, "✅ Stored upload "+v4+" again, recording that --as-of counts it from "+stamp3005+".")
			assert.Equal(t, stamp3005, e.manifestOf(t, prefix, v4).NotBefore.UTC().Format(time.RFC3339))
			assert.Contains(t, e.asOf3005(t, prefix, dataset, "2026-03-10"), "has no version at or before")

			// And a compaction, by the same rule.
			out, err = e.pruneKeeping(t, prefix, dataset, 1)
			require.NoError(t, err, out)
			assert.Contains(t, out, "Compacted upload "+v5)
			assert.Contains(t, e.asOf3005(t, prefix, dataset, "2026-03-10"), "has no version at or before")
			assert.Equal(t, v5, e.asOf3005(t, prefix, dataset, "2026-03-11"))
			locked.off.Store(true)
		})
	}
}

// TestStampVersion_AVersionCopiedToAnotherPrefix pins the #3035 review, 2.
// A stamp stored its manifest at the key of, and took its condition's read
// order from, the prefix the manifest records, not the one prune read it
// under. A version copied to another prefix records the first, so its stamp
// failed, saying it needs s3:PutObject. Prune refuses a dataset copied to
// another prefix before it plans (#1023), so the test calls the stamp.
func TestStampVersion_AVersionCopiedToAnotherPrefix(t *testing.T) {
	e := newUploadEmulator(t)
	const from, to = "prune-3005-copied-from", "prune-3005-copied-to"
	ids, _ := e.asOfFullChain3005(t, from)
	v4 := ids[3]
	body := e.manifestBody(t, from, v4)
	e.putManifestJSON3005(t, to, v4, gunzip3005(t, body))
	at, err := time.Parse(time.RFC3339, stamp3005)
	require.NoError(t, err)

	var warn strings.Builder
	stamped, err := stampVersion(context.Background(), "prune", &warn, e.s3, e.bucket, to, v4, at, nil)
	require.NoError(t, err, warn.String())
	assert.True(t, stamped)
	assert.Empty(t, warn.String())
	copied := e.manifestOf(t, to, v4)
	assert.Equal(t, stamp3005, copied.NotBefore.UTC().Format(time.RFC3339), "stamped where it was read")
	assert.Equal(t, from, copied.Prefix, "and recording the prefix it recorded: a stamp changes not_before alone")
	assert.Equal(t, body, e.manifestBody(t, from, v4), "the version it was copied from is as it was")
}

// TestPrune_AStampKeepsWhatALaterReleaseRecorded pins the #3035 review, 3:
// a stamp decoded the manifest into this release's struct and encoded it
// again, so a field a later release recorded, which this one doesn't know,
// was dropped. Now the stamp sets not_before in the JSON as stored, and
// keeps every other byte.
func TestPrune_AStampKeepsWhatALaterReleaseRecorded(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "prune-3005-later-fields"
	ids, dataset := e.asOfFullChain3005(t, prefix)
	v4 := ids[3]
	plain := gunzip3005(t, e.manifestBody(t, prefix, v4))
	const top = `"x_later_release": {"kept": [1, 2.50, "\u00e9"], "none": null},`
	const nested = `"x_later_file_field": true,`
	require.True(t, bytes.HasPrefix(plain, []byte("{\n")))
	plain = slices.Concat([]byte("{\n  "+top+"\n"), plain[2:])
	i := bytes.Index(plain, []byte(`"path": `))
	require.Positive(t, i)
	plain = slices.Concat(plain[:i], []byte(nested+" "), plain[i:])
	e.putManifestJSON3005(t, prefix, v4, plain)

	out, err := e.pruneKeeping(t, prefix, dataset, 2)
	require.NoError(t, err, out)
	assert.Contains(t, out, "✅ Stored upload "+v4+" again, recording that --as-of counts it from "+stamp3005+".")
	after := string(gunzip3005(t, e.manifestBody(t, prefix, v4)))
	assert.Contains(t, after, top, "a later release's field")
	assert.Contains(t, after, nested, "and one in a file's entry")
	added := ",\n  \"not_before\": \"" + stamp3005 + "\""
	assert.Equal(t, string(plain), strings.Replace(after, added, "", 1), "not_before is all a stamp adds")
	assert.Equal(t, stamp3005, e.manifestOf(t, prefix, v4).NotBefore.UTC().Format(time.RFC3339))
	assert.Contains(t, e.asOf3005(t, prefix, dataset, "2026-03-10"), "has no version at or before")
}

// TestPrune_DatesAVersionAnotherPruneCompacted pins the #3035 review, 4: a
// kept version prune compacts, which another prune compacted meanwhile, as
// a release before v0.57.0 compacts it, counting from the newest time of the
// versions it merged, got neither the time it counted from before the prune
// nor a stamp, and the prune deleted the version it continued all the same.
// Now prune stamps it.
func TestPrune_DatesAVersionAnotherPruneCompacted(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "prune-3005-compacted-meanwhile"
	ids, dataset := e.asOfFullChain3005(t, prefix)
	v4, v5 := ids[3], ids[4]
	chain := []*manifest.Manifest{e.manifestOf(t, prefix, v5), e.manifestOf(t, prefix, v4)}
	other := manifest.MergeView(chain)
	asCompaction(other, chain, time.Time{}, e.bucket, prefix, v5, dataset)
	require.Equal(t, "2000-01-02T00:00:00Z", other.NewestCreatedAt().UTC().Format(time.RFC3339),
		"as v0.56.0 compacts v5")

	// The other prune stores its compaction of v5 once this one has
	// planned, and before it compacts v5: at the read of v5 that checks
	// the listing again, which compares the versions it lists.
	var gets atomic.Int32
	var stored atomic.Pointer[error]
	meanwhile := &raceStep{every: true, match: isManifestGet(v5), run: func(*http.Request) {
		if gets.Add(1) == compactedAtGet3005 {
			err := other.UploadToS3(context.Background(), e.s3, true)
			stored.Store(&err)
		}
	}}
	raceProxy(t, meanwhile)
	out, err := e.pruneKeeping(t, prefix, dataset, 1)
	meanwhile.off.Store(true)
	require.NotNil(t, stored.Load(), "the other prune's compaction is stored")
	require.NoError(t, *stored.Load())
	require.NoError(t, err, out)
	assert.Contains(t, out, "✅ Upload "+v5+" is self-contained already (another prune compacted it meanwhile).")
	assert.Contains(t, out, "✅ Stored upload "+v5+" again, recording that --as-of counts it from "+stamp3005+".")
	assert.Contains(t, e.asOf3005(t, prefix, dataset, "2026-03-10"), "has no version at or before")
	assert.Contains(t, e.asOf3005(t, prefix, dataset, "2001-01-01"), "has no version at or before")
	assert.Equal(t, v5, e.asOf3005(t, prefix, dataset, "2026-03-11"))
	got := e.manifestOf(t, prefix, v5)
	assert.Equal(t, stamp3005, got.NotBefore.UTC().Format(time.RFC3339))
	require.NotNil(t, got.Compaction)
	assert.Equal(t, "2000-01-02T00:00:00Z", got.Compaction.NewestCreatedAt.UTC().Format(time.RFC3339),
		"the other prune's compaction, as it stored it")
}

// compactedAtGet3005 is the GET of v5's manifest, counted from the first,
// at which TestPrune_DatesAVersionAnotherPruneCompacted stores the other
// prune's compaction: prune's listing reads it first, then the listing
// again just before it compacts.
const compactedAtGet3005 = 2
