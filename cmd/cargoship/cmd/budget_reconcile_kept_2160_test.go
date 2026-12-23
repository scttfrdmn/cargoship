package cmd

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
)

// slowDownAt2160 is fakeBuckets failing a listing of one prefix with an
// error S3 can answer any request with, which isn't a denial.
type slowDownAt2160 struct {
	*fakeBuckets
	prefix string
}

func (f slowDownAt2160) ListObjectsV2(ctx context.Context, in *s3.ListObjectsV2Input, opts ...func(*s3.Options)) (
	*s3.ListObjectsV2Output, error) {
	if aws.ToString(in.Prefix) == f.prefix {
		return nil, errors.New("api error SlowDown: Please reduce your request rate")
	}
	return f.fakeBuckets.ListObjectsV2(ctx, in, opts...)
}

// TestListReconcileLocation_CountsWhatAResumeKeptUnderThePrefixCleaned pins
// #2160. A resume with #2052 of a direct upload before it under x//y sweeps
// x/y/uploads/V/files/, where the stopped run stored its files (#2111), by
// the rule manifest.CleanedLeftoverOf gives. It keeps and books an object
// there in an upload root below the upload's own that holds no manifest
// (keptNested), deletes one in no such root, and leaves one in a root that
// holds a manifest, or with a ".", ".." or empty segment, unbooked.
// Reconcile counted there only the files the manifest records and their
// copies (#2149), so a resize booked a kept object deleted while it stays
// billed. It counts it now, by that rule. Any other object in files/ there,
// neither a file the manifest records nor a copy of one, may be one a resume
// kept and booked (keptUnchecked, or a ghostship cycle's), or one no resume
// booked: the upload is held, its entry left as booked, with a warning that
// names the first such object, counts the rest, and says how to remove them,
// as one is held when S3 denies reconcile the check. Any other failure of the
// check stops the run. An upload with nothing kept there is counted as
// before. #2169: a file named "manifest.…" that no manifest object is named,
// such as the source's src/vendor/uploads/v1/manifest.txt, made the root it
// is in hold a manifest, so neither it nor any object beside it was counted,
// while the resume kept them. It holds none now.
func TestListReconcileLocation_CountsWhatAResumeKeptUnderThePrefixCleaned(t *testing.T) {
	standard := func(bytes, objects int64) map[string]cost.ListedClass {
		return map[string]cost.ListedClass{"STANDARD": {Bytes: bytes, Objects: objects, Oldest: cleanedAt, Newest: cleanedAt}}
	}
	const nested, nestedHeld = "files/wp/uploads/2024/old.jpg", "files/d/uploads/B/x.txt"
	const named2169 = "files/src/vendor/uploads/v1/manifest.txt" // a file of the source (#2169)
	for _, tc := range []struct {
		name string
		// stored is what x/y/uploads/V/ holds, by key below it; the upload's
		// files, a.txt (10) and b.txt (20), are under x//y.
		stored  map[string]int64
		denied  string // a prefix below x/y/uploads/V/ S3 denies listing
		slow    string // one it fails a listing of with SlowDown
		want    map[string]cost.ListedClass
		warns   string
		failure string // the run's error
	}{
		{name: "nothing kept there", want: standard(30, 2)},
		{name: "only the copy of a file", stored: map[string]int64{"files/a.txt": 10}, want: standard(40, 3)},
		{name: "an object in an upload root below the upload's own that holds no manifest",
			stored: map[string]int64{nested: 7}, want: standard(37, 3)},
		{name: "that, and the copy of a file", stored: map[string]int64{"files/a.txt": 10, nested: 7}, want: standard(47, 4)},
		// #2806: an object named like a manifest there holds the upload, as
		// one in its own root does (#2801), where its name alone made the
		// objects beside it another upload's.
		{name: "an object in an upload root below the upload's own that holds a manifest",
			stored: map[string]int64{nestedHeld: 5, "files/d/uploads/B/manifest.json.gz": 1},
			warns:  namedV("x/y/uploads/V/files/d/uploads/B/manifest.json.gz", "x/y/uploads/V/files/d/uploads/B/", 1)},
		// #2169: a file named manifest.… makes no root another upload's; a
		// manifest object does, found past names that sort before it.
		{name: "a file named manifest.txt in an upload root below the upload's own",
			stored: map[string]int64{named2169: 6}, want: standard(36, 3)},
		{name: "that, and a file beside it", stored: map[string]int64{named2169: 6, "files/src/vendor/uploads/v1/lib.go": 4},
			want: standard(40, 4)},
		{name: "that, beside a manifest", stored: map[string]int64{named2169: 6, "files/src/vendor/uploads/v1/manifest.a.txt": 2,
			"files/src/vendor/uploads/v1/manifest.json.gz": 1},
			warns: namedV("x/y/uploads/V/files/src/vendor/uploads/v1/manifest.a.txt", "x/y/uploads/V/files/src/vendor/uploads/v1/", 2)},
		// The #2764 review, finding 4: one with an empty, . or .. segment,
		// which the sweep passes over, was left out without a word. It holds
		// the upload now, as a stray does, but in a root that holds a
		// manifest.
		{name: "an object with an empty segment there", stored: map[string]int64{"files/d//e.txt": 3},
			warns: oddStrayV("x/y/uploads/V/files/d//e.txt", "", true)},
		{name: "an object with a . segment there", stored: map[string]int64{"files/./f.txt": 3},
			warns: oddStrayV("x/y/uploads/V/files/./f.txt", "", true)},
		{name: "an object with a .. segment there", stored: map[string]int64{"files/d/../f.txt": 3},
			warns: oddStrayV("x/y/uploads/V/files/d/../f.txt", "", true)},
		// A zero-byte key ending in "/", whose only empty segment is that
		// last one, is a folder marker, as the S3 console's Create folder
		// writes: it holds no bytes, so it is passed over, as before.
		{name: "a folder marker there", stored: map[string]int64{"files/d/": 0}, want: standard(30, 2)},
		{name: "the folder marker of files/", stored: map[string]int64{"files/": 0}, want: standard(30, 2)},
		{name: "a folder marker that holds bytes", stored: map[string]int64{"files/d/": 3},
			warns: oddStrayV("x/y/uploads/V/files/d/", "", true)},
		{name: "a zero-byte key with an empty segment before its last", stored: map[string]int64{"files/d//e/": 0},
			warns: oddStrayV("x/y/uploads/V/files/d//e/", "", true)},
		{name: "two objects with a . segment there", stored: map[string]int64{"files/./f.txt": 3, "files/./g.txt": 4},
			warns: oddStrayV("x/y/uploads/V/files/./f.txt", "1 more object", true)},
		{name: "one with a . segment there, and one the sweep deletes", stored: map[string]int64{"files/./f.txt": 3, "files/gone.txt": 9},
			warns: oddStrayV("x/y/uploads/V/files/./f.txt", "1 more object", false)},
		// The #2764 review, round 2, finding 1: its check failing holds the
		// upload, and doesn't stop the run, as no build before checked it.
		{name: "an object with a . segment in an upload root below the upload's own whose check S3 throttles",
			stored: map[string]int64{"files/d/uploads/B/./x.txt": 5}, slow: "files/d/uploads/B/manifest.",
			warns: `warning: checking whether the object "s3://b/x/y/uploads/V/files/d/uploads/B/./x.txt", in the upload's ` +
				`files/ directory under the prefix cleaned, at a key with an empty, "." or ".." segment, is another upload's, in ` +
				`an upload root below the upload's own, failed (list s3://b/x/y/uploads/V/files/d/uploads/B/manifest.: api ` +
				`error SlowDown: Please reduce your request rate), so reconcile can't tell whose it is` + refusedV +
				`  Run reconcile again once S3 answers that listing: the next run checks the object again.` + "\n"},
		{name: "an object with a . segment in an upload root below the upload's own that holds a manifest",
			stored: map[string]int64{"files/d/uploads/B/./x.txt": 5, "files/d/uploads/B/manifest.json.gz": 1},
			warns:  namedV("x/y/uploads/V/files/d/uploads/B/./x.txt", "x/y/uploads/V/files/d/uploads/B/", 1)},
		// #2696: one beside files/ may be a file a direct upload from v0.31.0
		// to v0.43.x stored there, which the sweep doesn't keep.
		{name: "an object beside files/", stored: map[string]int64{"g.txt": 3}, warns: strayBesideV("x/y/uploads/V/g.txt", "", "")},
		{name: "an object the sweep deletes", stored: map[string]int64{"files/gone.txt": 9, nested: 7},
			warns: strayV("x/y/uploads/V/files/gone.txt", "")},
		{name: "two such objects", stored: map[string]int64{"files/gone.txt": 9, "files/left.txt": 4, nested: 7},
			warns: strayV("x/y/uploads/V/files/gone.txt", "1 more object")},
		{name: "three such objects", stored: map[string]int64{"files/gone.txt": 9, "files/left.txt": 4, "files/z/y.txt": 2},
			warns: strayV("x/y/uploads/V/files/gone.txt", "2 more objects")},
		{name: "an object in a root below the upload's own S3 denies checking", stored: map[string]int64{nestedHeld: 5},
			denied: "files/d/uploads/B/manifest.",
			warns: `warning: S3 denied a listing reconcile needs to tell whether the object ` +
				`"s3://b/x/y/uploads/V/files/d/uploads/B/x.txt" is another upload's, in an upload root below the upload's own ` +
				`under the prefix cleaned (list s3://b/x/y/uploads/V/files/d/uploads/B/manifest.: api error AccessDenied: Access Denied)` +
				refusedV},
		{name: "a check that fails otherwise", stored: map[string]int64{nestedHeld: 5}, slow: "files/d/uploads/B/manifest.",
			failure: `list the roots of "s3://b/x/y/uploads/V/files/d/uploads/B/x.txt", to tell whether another upload's ` +
				`manifest is stored there: list s3://b/x/y/uploads/V/files/d/uploads/B/manifest.: api error SlowDown`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeBuckets{pageSize: 1}
			resumed2149(t, f, cleanedAt, map[string]int64{"a.txt": 10, "b.txt": 20})
			for k, n := range tc.stored {
				f.put("b", "x/y/uploads/V/"+k, n, s3types.ObjectStorageClassStandard, cleanedAt)
			}
			if tc.denied != "" {
				f.deniedPrefixes = map[string]bool{"b/x/y/uploads/V/" + tc.denied: true}
			}
			var c reconcileClient = f
			if tc.slow != "" {
				c = slowDownAt2160{fakeBuckets: f, prefix: "x/y/uploads/V/" + tc.slow}
			}

			var warned bytes.Buffer
			got, missing, err := listReconcileLocation(context.Background(), c, "b", "x//y", &warned)
			if tc.failure != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.failure)
				return
			}
			require.NoError(t, err)
			assert.False(t, missing)
			assert.Equal(t, tc.warns, warned.String())
			unmeasured := ""
			if tc.warns != "" {
				unmeasured = unmeasuredXY
			}
			assert.Equal(t, map[string]cost.ListedUpload{"V": {Manifest: true, Data: tc.want, Newest: cleanedAt, Unmeasured: unmeasured}}, withoutSmall(t, got))
		})
	}
}

// TestBudgetReconcile_LeavesWhatAResumeKeptBooked pins #2160 in the ledger.
// The resume booked the upload's files and an object it kept in an upload
// root below the upload's own under the prefix cleaned, 37 bytes in three
// objects, and they are all stored. Reconcile resized the entry to 30 bytes,
// "7 B in 1 objects deleted", while the object stays billed. The entry agrees
// with the listing now. An upload with nothing kept there agrees as before.
func TestBudgetReconcile_LeavesWhatAResumeKeptBooked(t *testing.T) {
	for _, tc := range []struct {
		name           string
		kept           map[string]int64 // under x/y/uploads/V/
		bytes, objects int64            // what the resume booked
	}{
		{name: "nothing kept", bytes: 30, objects: 2},
		{name: "an object in an upload root below the upload's own", kept: map[string]int64{"files/wp/uploads/2024/old.jpg": 7},
			bytes: 37, objects: 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reconcileStore(t)
			at := time.Now().Add(-time.Hour)
			f := &fakeBuckets{pageSize: 1}
			resumed2149(t, f, at, map[string]int64{"a.txt": 10, "b.txt": 20})
			for k, n := range tc.kept {
				f.put("b", "x/y/uploads/V/"+k, n, s3types.ObjectStorageClassStandard, at)
			}
			mgr, err := loadCostManager(context.Background())
			require.NoError(t, err)
			require.NoError(t, mgr.RecordCompletedUploadByClass(context.Background(), "V", []cost.ClassUsage{{
				StorageClass: cargoconfig.StorageClassStandard, SizeBytes: tc.bytes, StoredBytes: tc.bytes, Objects: tc.objects,
				Location: "s3://b/x//y"}}, "us-east-1", "V", "p", nil))

			out, err := reconcileRun(t, f, reconcileOptions{project: "p", apply: true})
			require.NoError(t, err, out)
			t.Log(out)
			assert.NotContains(t, out, "resized", "what the resume kept is stored")
			assert.NotContains(t, out, "objects deleted")
			assert.Contains(t, out, "Unchanged: 1 entries agree with the listing")
			entries := accrualEntryOf(t, "V")
			require.Len(t, entries, 1, "nothing was closed or opened")
			_, closed := entries[0].ClosedAt()
			assert.False(t, closed)
			assert.Equal(t, tc.bytes, entries[0].StoredBytes, "the entry keeps what the resume kept")
			assert.Equal(t, tc.objects, entries[0].Objects)
		})
	}
}
