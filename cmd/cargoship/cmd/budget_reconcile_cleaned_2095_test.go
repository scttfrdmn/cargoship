package cmd

import (
	"bytes"
	"context"
	"regexp"
	"testing"
	"time"

	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// cleanedAt is when the #2095 pins' objects are stored.
var cleanedAt = time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

// refusedV is how reconcile's warning of upload V, under x//y, that it can't
// count whole ends (#2106 review round 2, Low 1).
const refusedV = `, so reconcile counts none of upload "V"'s data, and leaves any entry of it unmeasured (manifest_only): ` +
	`a direct upload before v0.52.0 may have stored files of it under "x/y", and a count without them would book them as deleted` + "\n"

// unmeasuredXY is why the listing counts none of an upload's data under
// x//y that it can't count whole (cost.ListedUpload.Unmeasured), which the
// report gives as its entry's reason.
const unmeasuredXY = `a direct upload before v0.52.0 may have stored files of it under "x/y", which reconcile can't count ` +
	`(a warning says why), so it counts none of its data: a count without them would book them as deleted`

// storeManifest2095 stores m in f at key, as its body, gzipped.
func storeManifest2095(t *testing.T, f *fakeBuckets, key string, m *manifest.Manifest) {
	t.Helper()
	body, err := m.ToJSONCompressed()
	require.NoError(t, err)
	storeBody2095(f, key, body)
}

// storeBody2095 stores body in f's bucket b at key, listed in STANDARD at
// cleanedAt.
func storeBody2095(f *fakeBuckets, key string, body []byte) {
	f.put("b", key, int64(len(body)), s3types.ObjectStorageClassStandard, cleanedAt)
	if f.bodies == nil {
		f.bodies = map[string]map[string][]byte{"b": {}}
	}
	f.bodies["b"][key] = body
}

// TestListReconcileLocation_ReadsWhatItReadsAtOnePrefix pins what #2095 reads:
// under a prefix path.Join changes, each upload's plaintext final manifest,
// once, the compressed one where both are stored, as the readers do; and
// under any other prefix, and of an encrypted manifest, which only a chunked
// upload stores (--encrypt-manifest refuses direct mode), nothing: such a
// listing makes no GET. The upload's files are under the prefix cleaned,
// where #2123 lists them before it reads a manifest.
func TestListReconcileLocation_ReadsWhatItReadsAtOnePrefix(t *testing.T) {
	for _, tc := range []struct {
		prefix string
		want   []string
	}{
		{"x//y", []string{"x//y/uploads/V/manifest.json.gz"}},
		{"x/./y", []string{"x/./y/uploads/V/manifest.json.gz"}},
		{"x/y", nil},
		{"x/..", nil}, // the bucket root, #2095 item 4
	} {
		t.Run(tc.prefix, func(t *testing.T) {
			m, files := claimsUploadV()
			m.Prefix = tc.prefix
			f := &fakeBuckets{pageSize: 1000}
			for _, k := range files {
				f.put("b", k, 1, s3types.ObjectStorageClassStandard, cleanedAt)
			}
			storeManifest2095(t, f, manifest.UploadKey(tc.prefix, "V", manifest.ManifestFileNameGZ), m)
			storeManifest2095(t, f, manifest.UploadKey(tc.prefix, "V", manifest.ManifestFileName), m)
			storeBody2095(f, manifest.UploadKey(tc.prefix, "E", manifest.EncryptedManifestFileNameGZ), []byte("sealed"))
			_, _, err := listReconcileLocation(context.Background(), f, "b", tc.prefix, nil)
			require.NoError(t, err)
			assert.Equal(t, tc.want, f.got)
		})
	}
}

// TestListReconcileLocation_ReadsNoChunkedUploadsManifest pins #2106's
// review, Low: under a prefix path.Join changes, reconcile read every
// upload's manifest, a chunked upload's too, which can run to tens of MB on
// each run, and never records a file under the cleaned prefix. One whose
// root under the cleaned prefix holds nothing is read no more (#2123),
// chunked or not (#2656).
func TestListReconcileLocation_ReadsNoChunkedUploadsManifest(t *testing.T) {
	f := &fakeBuckets{pageSize: 1000}
	for id, chunk := range map[string]string{"C": "shard-0/chunk-0.tar.zst", "R": "shard-1/chunk-rebalance-3.tar.zst"} {
		m, _ := claimsUploadV()
		m.UploadID = id
		storeManifest2095(t, f, manifest.UploadKey("x//y", id, manifest.ManifestFileNameGZ), m)
		f.put("b", manifest.UploadKey("x//y", id, chunk), 9, s3types.ObjectStorageClassStandard, cleanedAt)
	}
	m, files := claimsUploadV()
	storeManifest2095(t, f, manifest.UploadKey("x//y", "V", manifest.ManifestFileNameGZ), m)
	for _, k := range files { // under the prefix cleaned, where #2123 lists them first
		f.put("b", k, 1, s3types.ObjectStorageClassStandard, cleanedAt)
	}
	_, _, err := listReconcileLocation(context.Background(), f, "b", "x//y", nil)
	require.NoError(t, err)
	assert.Equal(t, []string{"x//y/uploads/V/manifest.json.gz"}, f.got, "the direct upload's alone")
	// #2137 review, Medium: C's and R's roots under the prefix cleaned hold
	// nothing, so #2123's listing of them, first, reads neither manifest
	// whether they are chunked or not. #2656: a chunked upload's root there
	// is listed too, a LIST each on every run under such a prefix, as an
	// object named as a chunk is, stored by anyone who may PutObject under
	// the prefix, doesn't show that an upload stored nothing there. One S3
	// denies falls back to the GET of its manifest.
	assert.Contains(t, f.listed, "b/x/y/uploads/C/", "the chunked upload's root under the prefix cleaned is listed")
	assert.Contains(t, f.listed, "b/x/y/uploads/R/", "the rebalanced upload's root under the prefix cleaned is listed")
}

// TestBudgetReconcile_AnUploadLeftUnmeasuredElsewhereKeepsItsEntryOpen pins
// #2106's delta review, M1. Upload V's entry is recorded under s3://a/x//y,
// which holds none of it now, and s3://b/x//y holds it, but reconcile can't
// count it there: S3 doesn't serve its manifest, or denies listing its root
// under the prefix cleaned. Since it was refused there with no data at all,
// the entry was closed gone, booking a deletion of data that may have been
// moved there, which no run then adopts; with its manifest read, it stays
// open (replica). It stays open now, and a run with --adopt books no move.
func TestBudgetReconcile_AnUploadLeftUnmeasuredElsewhereKeepsItsEntryOpen(t *testing.T) {
	at := time.Now().Add(-time.Hour)
	for _, tc := range []struct {
		name   string
		unread bool   // the manifest has no body: a GET of it answers NoSuchKey
		denied string // a prefix of b that S3 denies listing
		adopt  bool
	}{
		{name: "a manifest S3 doesn't serve", unread: true},
		{name: "a manifest S3 doesn't serve, with --adopt", unread: true, adopt: true},
		{name: "S3 denies listing its root there", denied: "x/y/uploads/V/"},
		{name: "S3 denies listing its root there, with --adopt", denied: "x/y/uploads/V/", adopt: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reconcileStore(t)
			m := &manifest.Manifest{Version: manifest.ManifestVersion, UploadID: "V", Bucket: "b", Prefix: "x//y", SourcePath: "/src",
				Files: []manifest.FileEntry{
					{Path: "/src/t.txt", S3Key: "x//y/uploads/V/files/t.txt", Size: 5},
					{Path: "/src/a.txt", S3Key: "x/y/uploads/V/files/a.txt", Size: 1000},
				}}
			f := &fakeBuckets{pageSize: 1, deniedPrefixes: map[string]bool{}}
			if tc.denied != "" {
				f.deniedPrefixes["b/"+tc.denied] = true
			}
			for _, fe := range m.Files {
				f.put("b", fe.S3Key, fe.Size, s3types.ObjectStorageClassStandard, at)
			}
			if tc.unread {
				f.put("b", "x//y/uploads/V/manifest.json.gz", 9, s3types.ObjectStorageClassStandard, cleanedAt)
			} else {
				storeManifest2095(t, f, "x//y/uploads/V/manifest.json.gz", m)
			}
			mgr, err := loadCostManager(context.Background())
			require.NoError(t, err)
			require.NoError(t, mgr.RecordCompletedUploadByClass(context.Background(), "V", []cost.ClassUsage{{
				StorageClass: cargoconfig.StorageClassStandard, SizeBytes: 1005, StoredBytes: 1005, Objects: 2,
				Location: "s3://a/x//y"}}, "us-east-1", "V", "p", nil))

			var stderr bytes.Buffer
			out, err := reconcileRun(t, f, reconcileOptions{project: "p", locations: []string{"s3://b/x//y"}, apply: true, adopt: tc.adopt, stderr: &stderr})
			require.NoError(t, err, out)
			t.Log(out, stderr.String())
			assert.NotContains(t, out, "gone", "nothing of it is closed gone")
			assert.NotContains(t, out, "moved_", "no move is booked")
			es := accrualEntryOf(t, "V")
			require.Len(t, es, 1)
			assert.Empty(t, es[0].Closes, "it stays open")
			assert.Regexp(t, `manifest_only "V" \(project "p", "STANDARD", entry \w+\): none of its upload's objects is stored under "s3://a/x//y", `+
				`but its upload is stored under "s3://b/x//y", where reconcile counts none of it: `+regexp.QuoteMeta(unmeasuredXY), out)
		})
	}
}
