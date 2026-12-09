package cmd

import (
	"bytes"
	"context"
	"maps"
	"slices"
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

// TestListReconcileLocation_CountsADirectUploadsFilesUnderTheCleanedPrefix
// pins #2095, item 1. A direct upload before #2052 to x//y stored its
// manifest at x//y/uploads/V/ and its files at x/y/uploads/V/files/…, under
// the prefix path.Join cleaned. Reconcile listed x//y's uploads/ alone, found
// the manifest with nothing else, and left the upload's entry unmeasured
// (manifest_only) for good. It reads the manifest now, and counts each file
// it records there, as #2088 reads one (manifest.ObjectKeys): only a key of
// the entry's own, and none in a root another upload's manifest is in, whose
// ID and paths a manifest under x//y can claim (#2088 review, H1). An object
// there that no entry records isn't counted. #2106 review, Medium: an upload
// that records a key shaped like an upload's own (#2088 review, R2) has none
// of its files there counted, and is warned of: a count of some of them
// books the rest deleted.
func TestListReconcileLocation_CountsADirectUploadsFilesUnderTheCleanedPrefix(t *testing.T) {
	own := map[string]cost.ListedClass{"GLACIER_IR": {Bytes: 30, Objects: 2, Oldest: cleanedAt, Newest: cleanedAt.Add(time.Hour)}}
	for _, tc := range []struct {
		name string
		// besides is what x/y holds beside the files the manifest records.
		besides map[string]int64
		// claims is a path the manifest also records, at
		// x/y/uploads/V/<claims>, which x/y holds, 50 bytes.
		claims string
		// recorded is a key the manifest also records, as it is.
		recorded string
		want     map[string]cost.ListedClass // nil: none of it is counted
		warns    string                      // what it warns of; "" is nothing
	}{
		{name: "the upload's own, stored before the fix", want: own},
		{name: "another upload's, whose manifest is in that root",
			besides: map[string]int64{"x/y/uploads/V/manifest.json.gz": 1},
			warns: `warning: the root "s3://b/x/y/uploads/V/" holds a manifest, another upload's, whose files these are, ` +
				`so no file of upload "V" that a direct upload before v0.52.0 stored under "x/y" is counted, and it stays as listed` + "\n"},
		{name: "a partial upload's, whose partial manifest is in that root",
			besides: map[string]int64{"x/y/uploads/V/manifest.partial.json.gz": 1},
			warns: `warning: the root "s3://b/x/y/uploads/V/" holds a manifest, another upload's, whose files these are, ` +
				`so no file of upload "V" that a direct upload before v0.52.0 stored under "x/y" is counted, and it stays as listed` + "\n"},
		{name: "an entry recorded in neither of the upload's roots", recorded: "x//y/elsewhere/b.txt",
			warns: `warning: the manifest "s3://b/x//y/uploads/V/manifest.json.gz" records a file at "x//y/elsewhere/b.txt", ` +
				`which is in neither of the upload's roots, "x//y/uploads/V/" and "x/y/uploads/V/", so no file of upload "V" that a direct ` +
				`upload before v0.52.0 stored under "x/y" is counted, and it stays as listed` + "\n"},
		{name: "an object there that no entry records", besides: map[string]int64{"x/y/uploads/V/files/c.txt": 40}, want: own},
		{name: "an entry naming a chunk of the root", claims: "shard-0/chunk-0.tar.zst",
			warns: `warning: the manifest "s3://b/x//y/uploads/V/manifest.json.gz" records a file at "x/y/uploads/V/shard-0/chunk-0.tar.zst", ` +
				`which is shaped like an upload's own object, a chunk's or a manifest's, so no file of upload "V" that a direct upload ` +
				`before v0.52.0 stored under "x/y" is counted, and it stays as listed` + "\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, files := claimsUploadV()
			m.Files[0].Size, m.Files[1].Size = 10, 20
			f := &fakeBuckets{pageSize: 1}
			f.put("b", files[0], 10, s3types.ObjectStorageClassGlacierIr, cleanedAt)
			f.put("b", files[1], 20, s3types.ObjectStorageClassGlacierIr, cleanedAt.Add(time.Hour))
			for k, n := range tc.besides {
				f.put("b", k, n, s3types.ObjectStorageClassStandard, cleanedAt.Add(2*time.Hour))
			}
			if tc.claims != "" {
				k := "x/y/uploads/V/" + tc.claims
				m.Files = append(m.Files, manifest.FileEntry{Path: "/src/" + tc.claims, S3Key: k, Size: 50})
				f.put("b", k, 50, s3types.ObjectStorageClassGlacierIr, cleanedAt.Add(2*time.Hour))
			}
			if tc.recorded != "" {
				m.Files = append(m.Files, manifest.FileEntry{Path: "/src/elsewhere/b.txt", S3Key: tc.recorded, Size: 50})
			}
			storeManifest2095(t, f, "x//y/uploads/V/manifest.json.gz", m)

			var warned bytes.Buffer
			got, missing, err := listReconcileLocation(context.Background(), f, "b", "x//y", &warned)
			require.NoError(t, err)
			assert.False(t, missing)
			assert.Equal(t, tc.warns, warned.String())
			newest := cleanedAt
			if tc.want != nil {
				newest = cleanedAt.Add(time.Hour)
			}
			assert.Equal(t, map[string]cost.ListedUpload{"V": {Manifest: true, Data: tc.want, Newest: newest}}, got)
		})
	}
}

// TestListReconcileLocation_AManifestItCantReadLeavesItsUploadAsListed pins
// #2095's reading of a manifest under a prefix path.Join changes: one S3
// doesn't serve, one that doesn't decode, and one that records another
// upload ID are warned of, each, and the upload left as it is listed, its
// entry unmeasured as before. None stops the run, which reads nothing else
// than it did before (#2095); and a manifest of the upload's own that does
// read is counted beside them.
func TestListReconcileLocation_AManifestItCantReadLeavesItsUploadAsListed(t *testing.T) {
	m, files := claimsUploadV()
	f := &fakeBuckets{pageSize: 1000}
	for _, k := range files {
		f.put("b", k, 1, s3types.ObjectStorageClassStandard, cleanedAt)
	}
	storeManifest2095(t, f, "x//y/uploads/V/manifest.json.gz", m)
	f.put("b", "x//y/uploads/A/manifest.json.gz", 9, s3types.ObjectStorageClassStandard, cleanedAt) // no body: NoSuchKey
	storeBody2095(f, "x//y/uploads/B/manifest.json", []byte("{not a manifest"))
	other, _ := claimsUploadV()
	storeManifest2095(t, f, "x//y/uploads/C/manifest.json.gz", other) // records V

	var warned bytes.Buffer
	got, _, err := listReconcileLocation(context.Background(), f, "b", "x//y", &warned)
	require.NoError(t, err)
	t.Log(warned.String())
	assert.Equal(t, map[string]cost.ListedUpload{
		"A": {Manifest: true, Newest: cleanedAt},
		"B": {Manifest: true, Newest: cleanedAt},
		"C": {Manifest: true, Newest: cleanedAt},
		"V": {Manifest: true, Newest: cleanedAt, Data: map[string]cost.ListedClass{"STANDARD": {Bytes: 2, Objects: 2, Oldest: cleanedAt, Newest: cleanedAt}}},
	}, got)
	for _, want := range []string{
		`warning: read the manifest "s3://b/x//y/uploads/A/manifest.json.gz": `,
		`warning: the manifest "s3://b/x//y/uploads/B/manifest.json" can't be read: `,
		`warning: the manifest "s3://b/x//y/uploads/C/manifest.json.gz" records upload "V", not "C"`,
	} {
		assert.Contains(t, warned.String(), want)
	}
	assert.Equal(t, 3, bytes.Count(warned.Bytes(), []byte(`, so no file of upload `)), "each is said once")
	assert.Contains(t, warned.String(), `so no file of upload "A" that a direct upload before v0.52.0 stored under "x/y" is counted, `+
		"and it stays as listed\n")
}

// TestListReconcileLocation_ReadsWhatItReadsAtOnePrefix pins what #2095 reads:
// under a prefix path.Join changes, each upload's plaintext final manifest,
// once, the compressed one where both are stored, as the readers do; and
// under any other prefix, and of an encrypted manifest, which only a chunked
// upload stores (--encrypt-manifest refuses direct mode), nothing: such a
// listing makes no GET.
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
			m, _ := claimsUploadV()
			m.Prefix = tc.prefix
			f := &fakeBuckets{pageSize: 1000}
			storeManifest2095(t, f, manifest.UploadKey(tc.prefix, "V", manifest.ManifestFileNameGZ), m)
			storeManifest2095(t, f, manifest.UploadKey(tc.prefix, "V", manifest.ManifestFileName), m)
			storeBody2095(f, manifest.UploadKey(tc.prefix, "E", manifest.EncryptedManifestFileNameGZ), []byte("sealed"))
			_, _, err := listReconcileLocation(context.Background(), f, "b", tc.prefix, nil)
			require.NoError(t, err)
			assert.Equal(t, tc.want, f.got)
		})
	}
}

// TestBudgetReconcile_CountsAllOfAnUploadsCleanedFilesOrNone pins #2106's
// review, Medium. Reconcile's resize books what an entry's listing lost as
// deleted, early deletion with it, so a count of some of an upload's files
// under the cleaned prefix booked the rest deleted, which never were. Two
// shapes skipped some: the upload's own files holding a tree shaped like an
// upload's root, files/d/uploads/B/manifest.json, whose root Holding found
// held, one key at a time; and a direct upload from v0.31.0 to v0.43.x, which
// stored files at uploads/<id>/<path>, of a source with a top-level shard-…
// directory, which is shaped like a chunk. Holding is asked of the upload's
// own root now, once; and an upload that records a key it can't count has
// none of them counted, and stays as listed.
func TestBudgetReconcile_CountsAllOfAnUploadsCleanedFilesOrNone(t *testing.T) {
	at := time.Now().Add(-time.Hour)
	for _, tc := range []struct {
		name, version string
		files         map[string]int64 // path under /src: its key under x/y/uploads/V/
		keyed         string           // the key's form: "files/" + path, or path
		want          string           // what the report says of the entry
	}{
		{"its own tree holds an upload's shape", manifest.ManifestVersion,
			map[string]int64{"a.txt": 1, "b.txt": 1, "d/uploads/B/manifest.json": 100, "d/uploads/B/data.bin": 1000}, "files/",
			"Unchanged: 1 entries agree with the listing"},
		{"a v0.31.0 to v0.43.x source with a shard- directory", "2.2",
			map[string]int64{"a.txt": 1, "shard-data/c.txt": 1000}, "",
			"manifest_only"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reconcileStore(t)
			m := &manifest.Manifest{Version: tc.version, UploadID: "V", Bucket: "b", Prefix: "x//y", SourcePath: "/src"}
			f := &fakeBuckets{pageSize: 1}
			var total int64
			for _, p := range slices.Sorted(maps.Keys(tc.files)) {
				key := "x/y/uploads/V/" + tc.keyed + p
				m.Files = append(m.Files, manifest.FileEntry{Path: "/src/" + p, S3Key: key, Size: tc.files[p]})
				f.put("b", key, tc.files[p], s3types.ObjectStorageClassStandard, at)
				total += tc.files[p]
			}
			storeManifest2095(t, f, "x//y/uploads/V/manifest.json.gz", m)
			mgr, err := loadCostManager(context.Background())
			require.NoError(t, err)
			require.NoError(t, mgr.RecordCompletedUploadByClass(context.Background(), "V", []cost.ClassUsage{{
				StorageClass: cargoconfig.StorageClassStandard, SizeBytes: total, StoredBytes: total, Objects: int64(len(tc.files)),
				Location: "s3://b/x//y"}}, "us-east-1", "V", "p", nil))

			out, err := reconcileRun(t, f, reconcileOptions{project: "p"})
			require.NoError(t, err, out)
			t.Log(out)
			assert.NotContains(t, out, "deleted", "nothing was deleted")
			assert.NotContains(t, out, "resized")
			assert.Contains(t, out, tc.want)
		})
	}
}

// TestListReconcileLocation_ReadsNoChunkedUploadsManifest pins #2106's
// review, Low: under a prefix path.Join changes, reconcile read every
// upload's manifest, a chunked upload's too, which can run to tens of MB on
// each run, and never records a file under the cleaned prefix. One whose
// root holds a chunk, a plain one or a balance's, is read no more.
func TestListReconcileLocation_ReadsNoChunkedUploadsManifest(t *testing.T) {
	f := &fakeBuckets{pageSize: 1000}
	for id, chunk := range map[string]string{"C": "shard-0/chunk-0.tar.zst", "R": "shard-1/chunk-rebalance-3.tar.zst"} {
		m, _ := claimsUploadV()
		m.UploadID = id
		storeManifest2095(t, f, manifest.UploadKey("x//y", id, manifest.ManifestFileNameGZ), m)
		f.put("b", manifest.UploadKey("x//y", id, chunk), 9, s3types.ObjectStorageClassStandard, cleanedAt)
	}
	m, _ := claimsUploadV()
	storeManifest2095(t, f, manifest.UploadKey("x//y", "V", manifest.ManifestFileNameGZ), m)
	_, _, err := listReconcileLocation(context.Background(), f, "b", "x//y", nil)
	require.NoError(t, err)
	assert.Equal(t, []string{"x//y/uploads/V/manifest.json.gz"}, f.got, "the direct upload's alone")
}
