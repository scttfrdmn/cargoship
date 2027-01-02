package cmd

import (
	"bytes"
	"context"
	"maps"
	"regexp"
	"slices"
	"strings"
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
// namedRootV is why reconcile holds upload V, under x//y, whose root under
// the prefix cleaned holds an object named like a manifest (#2801).
const namedRootV = `the root "s3://b/x/y/uploads/V/" holds an object named like a manifest, which may be another upload's, ` +
	`and no name tells whether the objects there are this upload's files or that upload's`

const refusedV = `, so reconcile counts none of upload "V"'s data, and leaves any entry of it unmeasured (manifest_only): ` +
	`a direct upload before v0.52.0 may have stored files of it under "x/y", and a count without them would book them as deleted` + "\n"

// strayV is how reconcile warns of upload V, under x//y, whose root under the
// prefix cleaned holds key, in its files/ root, and more objects there, more
// ("" for none), each neither a file the manifest records nor a copy of one,
// in no upload root that holds a manifest (#2160). A resume may have kept and
// booked them, or not, so the warning claims neither, and says what to do.
func strayV(key, more string) string {
	if more == "" {
		return `warning: the upload's root under the prefix cleaned holds "s3://b/` + key + `", which is neither a file the ` +
			`manifest records nor a copy of one, in no upload root that holds a manifest: a resume may have kept and booked ` +
			`it, so reconcile can't tell what the entry counts` + refusedV +
			`  If it isn't another tool's object, remove it, for example with aws s3 rm, and the next run measures the ` +
			`upload; until then each run leaves the entry as booked. A ghostship cycle keeps such an object until a role ` +
			`with s3:DeleteObject removes it.` + "\n"
	}
	return `warning: the upload's root under the prefix cleaned holds "s3://b/` + key + `" and ` + more + `, which are ` +
		`neither files the manifest records nor copies of them, in no upload root that holds a manifest: a resume may ` +
		`have kept and booked them, so reconcile can't tell what the entry counts` + refusedV +
		`  If they aren't another tool's objects, remove them, for example with aws s3 rm, and the next run measures the ` +
		`upload; until then each run leaves the entry as booked. A ghostship cycle keeps such objects until a role with ` +
		`s3:DeleteObject removes them.` + "\n"
}

// oddStrayV is strayV for strays under files/ of which one or more, the
// first, key, among them, has an empty, "." or ".." segment, which a
// resume's sweep passes over (the #2764 review, finding 4); allOdd when each
// has. The warning says to remove them with aws s3api, which sends a key
// exactly as given.
func oddStrayV(key, more string, allOdd bool) string {
	reason := `a resume may have kept and booked them, so reconcile can't tell what the entry counts`
	if allOdd {
		reason = `their keys have an empty, "." or ".." segment, as no release's key for a file does, and a resume's sweep ` +
			`leaves such objects unbooked, so reconcile can't tell whose they are, nor whether the entry counts them`
	}
	if more == "" {
		return `warning: the upload's root under the prefix cleaned holds "s3://b/` + key + `", which is neither a file the ` +
			`manifest records nor a copy of one, in no upload root that holds a manifest: its key has an empty, "." or ".." ` +
			`segment, as no release's key for a file does, and a resume's sweep leaves such an object unbooked, so reconcile ` +
			`can't tell whose it is, nor whether the entry counts it` + refusedV +
			`  If it isn't another tool's object, remove it, for example with aws s3api delete-object, which sends its key ` +
			`exactly as given, and the next run measures the upload; until then each run leaves the entry as booked. A ` +
			`ghostship cycle keeps such an object until a role with s3:DeleteObject removes it.` + "\n"
	}
	return `warning: the upload's root under the prefix cleaned holds "s3://b/` + key + `" and ` + more + `, which are ` +
		`neither files the manifest records nor copies of them, in no upload root that holds a manifest: ` + reason + refusedV +
		`  If they aren't another tool's objects, remove them, for example with aws s3api delete-object, which sends each ` +
		`key exactly as given, and the next run measures the upload; until then each run leaves the entry as booked. A ` +
		`ghostship cycle keeps such objects until a role with s3:DeleteObject removes them.` + "\n"
}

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

// TestListReconcileLocation_CountsADirectUploadsFilesUnderTheCleanedPrefix
// pins #2095, item 1. A direct upload before #2052 to x//y stored its
// manifest at x//y/uploads/V/ and its files at x/y/uploads/V/files/…, under
// the prefix path.Join cleaned. Reconcile listed x//y's uploads/ alone, found
// the manifest with nothing else, and left the upload's entry unmeasured
// (manifest_only) for good. It reads the manifest now, and counts each file
// it records there, as #2088 reads one (manifest.ObjectKeys): only a key of
// the entry's own, and none in a root another upload's manifest is in, whose
// ID and paths a manifest under x//y can claim (#2088 review, H1). An object
// there that no entry records isn't counted. #2160: one in the upload's
// files/ root there holds the upload, as a resume's sweep deletes such an
// object, and books it only when it couldn't check its roots or delete it;
// one beside files/, which the sweep doesn't look at, still isn't counted.
// #2106 review, Medium: an upload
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
			warns:   `warning: ` + namedRootV + refusedV},
		{name: "a partial upload's, whose partial manifest is in that root",
			besides: map[string]int64{"x/y/uploads/V/manifest.partial.json.gz": 1},
			warns:   `warning: ` + namedRootV + refusedV},
		{name: "an entry recorded in neither of the upload's roots", recorded: "x//y/elsewhere/b.txt",
			warns: `warning: the manifest "s3://b/x//y/uploads/V/manifest.json.gz" records a file at "x//y/elsewhere/b.txt", ` +
				`which is in neither of the upload's roots, "x//y/uploads/V/" and "x/y/uploads/V/"` + refusedV},
		// #2160: a resume may have kept and booked such an object, or not,
		// so the upload is held.
		{name: "an object there that no entry records", besides: map[string]int64{"x/y/uploads/V/files/c.txt": 40},
			warns: strayV("x/y/uploads/V/files/c.txt", "")},
		// #2696: it may be a file of V that a direct upload from v0.31.0 to
		// v0.43.x stored there, which the manifest doesn't record.
		{name: "an object beside files/ that no entry records, which refuses V", besides: map[string]int64{"x/y/uploads/V/c.txt": 40},
			warns: strayBesideV("x/y/uploads/V/c.txt", "", "")},
		{name: "an entry naming a chunk of the root", claims: "shard-0/chunk-0.tar.zst",
			warns: `warning: the manifest "s3://b/x//y/uploads/V/manifest.json.gz" records a file at "x/y/uploads/V/shard-0/chunk-0.tar.zst", ` +
				`which is shaped like an upload's own object, a chunk's or a manifest's` + refusedV},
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
				m.Files = append(m.Files, manifest.FileEntry{Path: "/src/" + tc.claims, S3Key: k, Size: 50, ObjectETag: "e", Mode: new(uint32(0o644))})
				f.put("b", k, 50, s3types.ObjectStorageClassGlacierIr, cleanedAt.Add(2*time.Hour))
			}
			if tc.recorded != "" {
				m.Files = append(m.Files, manifest.FileEntry{Path: "/src/elsewhere/b.txt", S3Key: tc.recorded, Size: 50, ObjectETag: "e", Mode: new(uint32(0o644))})
			}
			storeManifest2095(t, f, "x//y/uploads/V/manifest.json.gz", m)

			var warned bytes.Buffer
			got, missing, err := listReconcileLocation(context.Background(), f, "b", "x//y", &warned)
			require.NoError(t, err)
			assert.False(t, missing)
			assert.Equal(t, tc.warns, warned.String())
			newest, unmeasured := cleanedAt, ""
			if tc.want != nil {
				newest = cleanedAt.Add(time.Hour)
			}
			if tc.warns != "" {
				unmeasured = unmeasuredXY
			}
			assert.Equal(t, map[string]cost.ListedUpload{"V": {Manifest: true, Data: tc.want, Newest: newest, Unmeasured: unmeasured}}, withoutSmall(t, got))
		})
	}
}

// TestListReconcileLocation_AManifestItCantReadLeavesItsUploadUnmeasured pins
// #2095's reading of a manifest under a prefix path.Join changes: one S3
// doesn't serve, one that doesn't decode, and one that records another
// upload ID are warned of, each, and the upload left with no data counted,
// its entry unmeasured (manifest_only), even where its root under the
// prefix as typed holds some (#2106 review round 2, Low 1). None stops the
// run; and a manifest of the upload's own that does read is counted beside
// them. Each upload's root under the prefix cleaned holds a file, so its
// manifest is read (#2123).
func TestListReconcileLocation_AManifestItCantReadLeavesItsUploadUnmeasured(t *testing.T) {
	m, files := claimsUploadV()
	f := &fakeBuckets{pageSize: 1000}
	for _, k := range files {
		f.put("b", k, 1, s3types.ObjectStorageClassStandard, cleanedAt)
	}
	storeManifest2095(t, f, "x//y/uploads/V/manifest.json.gz", m)
	f.put("b", "x//y/uploads/A/manifest.json.gz", 9, s3types.ObjectStorageClassStandard, cleanedAt) // no body: NoSuchKey
	f.put("b", "x//y/uploads/A/files/t.txt", 5, s3types.ObjectStorageClassStandard, cleanedAt)
	storeBody2095(f, "x//y/uploads/B/manifest.json", []byte("{not a manifest"))
	other, _ := claimsUploadV()
	storeManifest2095(t, f, "x//y/uploads/C/manifest.json.gz", other) // records V
	// #2123: each holds a file under the prefix cleaned, so its manifest is
	// read: one whose root there holds nothing is counted without it.
	for _, id := range []string{"A", "B", "C"} {
		f.put("b", "x/y/uploads/"+id+"/files/a.txt", 1, s3types.ObjectStorageClassStandard, cleanedAt)
	}

	var warned bytes.Buffer
	got, _, err := listReconcileLocation(context.Background(), f, "b", "x//y", &warned)
	require.NoError(t, err)
	t.Log(warned.String())
	assert.Equal(t, map[string]cost.ListedUpload{
		"A": {Manifest: true, Newest: cleanedAt, Unmeasured: unmeasuredXY},
		"B": {Manifest: true, Newest: cleanedAt, Unmeasured: unmeasuredXY},
		"C": {Manifest: true, Newest: cleanedAt, Unmeasured: unmeasuredXY},
		"V": {Manifest: true, Newest: cleanedAt, Data: map[string]cost.ListedClass{"STANDARD": {Bytes: 2, Objects: 2, Oldest: cleanedAt, Newest: cleanedAt}}},
	}, withoutSmall(t, got))
	for _, want := range []string{
		`warning: read the manifest "s3://b/x//y/uploads/A/manifest.json.gz": `,
		`warning: the manifest "s3://b/x//y/uploads/B/manifest.json" can't be read: `,
		`warning: the manifest "s3://b/x//y/uploads/C/manifest.json.gz" records upload "V", not "C"`,
	} {
		assert.Contains(t, warned.String(), want)
	}
	assert.Equal(t, 3, bytes.Count(warned.Bytes(), []byte(`, and leaves any entry of it unmeasured (manifest_only): `)), "each is said once")
	assert.Contains(t, warned.String(), `, so reconcile counts none of upload "A"'s data, and leaves any entry of it unmeasured (manifest_only): `+
		`a direct upload before v0.52.0 may have stored files of it under "x/y", and a count without them would book them as deleted`+"\n")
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
// none of them counted, and is left unmeasured.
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
				m.Files = append(m.Files, manifest.FileEntry{Path: "/src/" + p, S3Key: key, Size: tc.files[p], ObjectETag: "e", Mode: new(uint32(0o644))})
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
			assert.NotContains(t, out, "objects deleted", "nothing was deleted")
			assert.NotContains(t, out, "resized")
			assert.Contains(t, out, tc.want)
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

// TestBudgetReconcile_LeavesAnUploadItCantCountWholeUnmeasured pins #2106's
// review round 2, Lows 1 and 2. An upload can have files under both of its
// roots: a resume of a direct upload before #2052 keeps the files the
// interrupted run stored under the prefix cleaned, and stores the rest under
// the prefix as typed (#2103). When reconcile refused to count its files
// under the cleaned prefix, it still counted those under the prefix as
// typed, and the resize booked the rest deleted, early deletion with them.
// An upload whose only keys there can't be counted wasn't warned of, and
// was resized the same way. And S3 denying a LIST there, as a policy whose
// s3:ListBucket has an s3:prefix condition does, stopped the run at the
// project's own location, where a denied GET of the manifest only warned.
// Each is warned of now, and the upload left unmeasured (manifest_only),
// none of its data counted.
func TestBudgetReconcile_LeavesAnUploadItCantCountWholeUnmeasured(t *testing.T) {
	tail := strings.TrimSuffix(refusedV, "\n")
	const manifestAt = `the manifest "s3://b/x//y/uploads/V/manifest.json.gz"`
	const deniedRoot = `S3 denied listing the upload's root under the prefix cleaned, "s3://b/x/y/uploads/V/" (`
	both := map[string]int64{"files/a.txt": 1000, "files/b.txt": 1}
	at := time.Now().Add(-time.Hour)
	for _, tc := range []struct {
		name string
		// cleaned is what the manifest records under x/y/uploads/V/, by name
		// there, which x/y holds. It records t.txt, 5 B stored under
		// x//y/uploads/V/files/, too.
		cleaned  map[string]int64
		recorded string           // a key the manifest records too, of 50 B, which isn't stored
		besides  map[string]int64 // what x/y holds beside them
		unread   bool             // the manifest has no body: a GET of it answers NoSuchKey
		denied   string           // a prefix of b that S3 denies listing
		warns    string           // the warning's start, before tail
	}{
		{name: "both roots, and a key shaped like a chunk there",
			cleaned: map[string]int64{"files/a.txt": 1000, "files/b.txt": 1, "shard-0/chunk-0.tar.zst": 50},
			warns: manifestAt + ` records a file at "x/y/uploads/V/shard-0/chunk-0.tar.zst", ` +
				`which is shaped like an upload's own object, a chunk's or a manifest's`},
		{name: "both roots, and a key in neither", cleaned: both, recorded: "x//y/elsewhere/c.txt",
			warns: manifestAt + ` records a file at "x//y/elsewhere/c.txt", ` +
				`which is in neither of the upload's roots, "x//y/uploads/V/" and "x/y/uploads/V/"`},
		{name: "both roots, and a manifest in its root there", cleaned: both,
			besides: map[string]int64{"x/y/uploads/V/manifest.json.gz": 1},
			warns:   namedRootV},
		{name: "both roots, and a manifest S3 doesn't serve", cleaned: both, unread: true,
			warns: `read the manifest "s3://b/x//y/uploads/V/manifest.json.gz": NoSuchKey: The specified key does not exist.`},
		{name: "only a key it can't count there", cleaned: map[string]int64{"shard-0/chunk-0.tar.zst": 50},
			warns: manifestAt + ` records a file at "x/y/uploads/V/shard-0/chunk-0.tar.zst", ` +
				`which is shaped like an upload's own object, a chunk's or a manifest's`},
		{name: "both roots, and S3 denies listing its root there", cleaned: both, denied: "x/y/uploads/V/", warns: deniedRoot},
		{name: "both roots, and S3 denies listing its root there for a manifest", cleaned: both,
			denied: "x/y/uploads/V/manifest.", warns: deniedRoot},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reconcileStore(t)
			m := &manifest.Manifest{Version: manifest.ManifestVersion, UploadID: "V", Bucket: "b", Prefix: "x//y", SourcePath: "/src",
				Files: []manifest.FileEntry{{Path: "/src/t.txt", S3Key: "x//y/uploads/V/files/t.txt", Size: 5, ObjectETag: "e", Mode: new(uint32(0o644))}}}
			f := &fakeBuckets{pageSize: 1, deniedPrefixes: map[string]bool{}}
			if tc.denied != "" {
				f.deniedPrefixes["b/"+tc.denied] = true
			}
			f.put("b", "x//y/uploads/V/files/t.txt", 5, s3types.ObjectStorageClassStandard, at)
			total, objects := int64(5), int64(1)
			for _, name := range slices.Sorted(maps.Keys(tc.cleaned)) {
				key := "x/y/uploads/V/" + name
				m.Files = append(m.Files, manifest.FileEntry{Path: "/src/" + strings.TrimPrefix(name, "files/"), S3Key: key, Size: tc.cleaned[name], ObjectETag: "e", Mode: new(uint32(0o644))})
				f.put("b", key, tc.cleaned[name], s3types.ObjectStorageClassStandard, at)
				total, objects = total+tc.cleaned[name], objects+1
			}
			if tc.recorded != "" {
				m.Files = append(m.Files, manifest.FileEntry{Path: "/src/elsewhere/c.txt", S3Key: tc.recorded, Size: 50, ObjectETag: "e", Mode: new(uint32(0o644))})
				total, objects = total+50, objects+1
			}
			for k, n := range tc.besides {
				f.put("b", k, n, s3types.ObjectStorageClassStandard, at)
			}
			if tc.unread {
				f.put("b", "x//y/uploads/V/manifest.json.gz", 9, s3types.ObjectStorageClassStandard, cleanedAt)
			} else {
				storeManifest2095(t, f, "x//y/uploads/V/manifest.json.gz", m)
			}
			mgr, err := loadCostManager(context.Background())
			require.NoError(t, err)
			require.NoError(t, mgr.RecordCompletedUploadByClass(context.Background(), "V", []cost.ClassUsage{{
				StorageClass: cargoconfig.StorageClassStandard, SizeBytes: total, StoredBytes: total, Objects: objects,
				Location: "s3://b/x//y"}}, "us-east-1", "V", "p", nil))

			var stderr bytes.Buffer
			out, err := reconcileRun(t, f, reconcileOptions{project: "p", stderr: &stderr})
			require.NoError(t, err, out)
			t.Log(out, stderr.String())
			assert.NotContains(t, out, "resized", "none of its data is counted")
			assert.NotContains(t, out, "objects deleted", "nothing was deleted")
			assert.Regexp(t, `manifest_only "V" \(project "p", "STANDARD", entry \w+\): `+regexp.QuoteMeta(unmeasuredXY)+"\n", out)
			assert.NotContains(t, out, "before v0.31.0", "its reason is its own")
			warned := strings.Split(strings.TrimSuffix(stderr.String(), "\n"), "\n")
			require.Len(t, warned, 1, "one warning, of the upload")
			assert.True(t, strings.HasPrefix(warned[0], "warning: "+tc.warns), warned[0])
			assert.True(t, strings.HasSuffix(warned[0], tail), warned[0])
		})
	}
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
					{Path: "/src/t.txt", S3Key: "x//y/uploads/V/files/t.txt", Size: 5, ObjectETag: "e", Mode: new(uint32(0o644))},
					{Path: "/src/a.txt", S3Key: "x/y/uploads/V/files/a.txt", Size: 1000, ObjectETag: "e", Mode: new(uint32(0o644))},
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
