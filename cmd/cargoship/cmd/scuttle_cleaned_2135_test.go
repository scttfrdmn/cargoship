package cmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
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

// The tests of #2135 use a stub lister: the emulator stored x//y/k and x/y/k
// at one path before v0.136.0 (#2142).

// keptOf is kept, an upload, its root and how many objects it holds there,
// or that its listing failed, each a line, for a comparison.
func keptOf(kept []keptCleaned) []string {
	var out []string
	for _, k := range kept {
		if k.err != nil {
			out = append(out, fmt.Sprintf("%s %s %s unlisted", k.upload.prefix, k.upload.id, k.root))
			continue
		}
		out = append(out, fmt.Sprintf("%s %s %s %d", k.upload.prefix, k.upload.id, k.root, len(k.objects)))
	}
	return out
}

// TestCleanedRootsKept_FindsTheFilesAScuttleLeavesUnderTheCleanedPrefix pins
// #2135's scan. A direct upload before #2052 to x//y stored its manifest at
// x//y/uploads/V/ and its files under the prefix as path.Join cleaned it,
// x/y/uploads/V/files/…, which a scuttle of x//y doesn't delete and didn't
// say so of. Each upload whose manifest or control object a sweep's listing
// holds, under a prefix path.Join changes, has its root under the cleaned
// prefix listed, unless the sweep holds that root too; one that holds
// objects and no manifest or control object of the upload stored there
// (#2088 review, H1) is kept, and so is one whose listing fails.
func TestCleanedRootsKept_FindsTheFilesAScuttleLeavesUnderTheCleanedPrefix(t *testing.T) {
	const (
		own = "x//y/uploads/V/manifest.json.gz"
		a   = "x/y/uploads/V/files/a.txt"
		b   = "x/y/uploads/V/files/b.txt"
	)
	pre2052 := map[string]int64{own: 100, a: 10, b: 20}
	with := func(keys map[string]int64) map[string]int64 {
		out := maps.Clone(pre2052)
		maps.Copy(out, keys)
		return out
	}
	for _, tc := range []struct {
		name   string
		sweep  string
		stored map[string]int64
		denied string // a prefix of b that S3 denies listing
		want   []string
		// lists is whether the root x/y/uploads/V/ is listed.
		lists bool
	}{
		{name: "a direct upload before #2052", sweep: "x//y/", stored: pre2052,
			want: []string{"x//y V x/y/uploads/V/ 2"}, lists: true},
		{name: "one stored since #2052", sweep: "x//y/", lists: true,
			stored: map[string]int64{own: 100, "x//y/uploads/V/files/a.txt": 10}},
		{name: "another upload's manifest in that root", sweep: "x//y/", lists: true,
			stored: with(map[string]int64{"x/y/uploads/V/manifest.json.gz": 1})},
		{name: "a partial upload's manifest in that root", sweep: "x//y/", lists: true,
			stored: with(map[string]int64{"x/y/uploads/V/manifest.partial.json.gz": 1})},
		{name: "a sweep of the upload's own root", sweep: "x//y/uploads/V/", stored: pre2052,
			want: []string{"x//y V x/y/uploads/V/ 2"}, lists: true},
		{name: "an upload with a partial manifest alone", sweep: "x//y/", lists: true,
			stored: map[string]int64{"x//y/uploads/V/manifest.partial.json.gz": 5, a: 10},
			want:   []string{"x//y V x/y/uploads/V/ 1"}},
		{name: "a legacy root", sweep: "x//y/", stored: map[string]int64{"x//y//uploads/V/manifest.json.gz": 100, a: 10},
			want: []string{"x//y V x/y/uploads/V/ 1"}, lists: true},
		{name: "x/./y", sweep: "x/./y/", stored: map[string]int64{"x/./y/uploads/V/manifest.json.gz": 100, a: 10, b: 20},
			want: []string{"x/./y V x/y/uploads/V/ 2"}, lists: true},
		{name: "S3 denies listing that root", sweep: "x//y/", stored: pre2052, denied: "b/x/y/uploads/V/",
			want: []string{"x//y V x/y/uploads/V/ unlisted"}, lists: true},
		{name: "a sweep that holds that root too", sweep: "x/", stored: pre2052},
		{name: "the whole bucket", sweep: "", stored: pre2052},
		{name: "a prefix path.Join leaves as it is", sweep: "x/y/",
			stored: map[string]int64{"x/y/uploads/V/manifest.json.gz": 100, a: 10}},
		{name: "a file of the upload's shaped like another upload's root", sweep: "x//y/",
			stored: with(map[string]int64{"x//y/uploads/V/files/d/uploads/B/f.txt": 1}),
			want:   []string{"x//y V x/y/uploads/V/ 2"}, lists: true},
		// #2141 (c) review, I1 (a): a key under an upload's root is that
		// upload's object, whatever its name holds below it, as
		// uploadOwners takes it, so its manifest.json is no upload B's.
		{name: "a file of the upload's named like another upload's manifest", sweep: "x//y/",
			stored: with(map[string]int64{"x//y/uploads/V/files/d/uploads/B/manifest.json": 1}),
			want:   []string{"x//y V x/y/uploads/V/ 2"}, lists: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeBuckets{pageSize: 1, deniedPrefixes: map[string]bool{}}
			for k, n := range tc.stored {
				f.put("b", k, n, s3types.ObjectStorageClassStandard, cleanedAt)
			}
			ctx := context.Background()
			before, err := listObjectsUnder(ctx, f, "b", []string{tc.sweep})
			require.NoError(t, err)
			if tc.denied != "" {
				f.deniedPrefixes[tc.denied] = true
			}
			assert.Equal(t, tc.want, keptOf(cleanedRootsKept(ctx, f, "b", tc.sweep, maps.Keys(before))))
			assert.Equal(t, tc.lists, slices.Contains(f.listed, "b/x/y/uploads/V/"), "listed: %v", f.listed)
			assert.NotContains(t, f.listed, "b/x/y/uploads/V/files/d/uploads/B/", "a file's name isn't an upload's root")
		})
	}
}

// TestPrintKeptCleaned_SaysWhatAScuttleLeavesAndHowToDeleteIt pins #2135's
// notice: each upload's root under the prefix cleaned that a scuttle leaves,
// what it holds, and the scuttle that deletes it, to run before this one
// (#2150 review, M1). With a budget store, it says that this scuttle then
// closes the entry, that after it a reconcile keeps the entry open while the
// root holds objects (#2136), and names the reconcile that closes it after
// the root's scuttle (TestScuttleAdvice_TheRootFirstClosesTheEntry). #2150 review, N2: each
// argument is quoted, so a prefix with a space pastes as one.
func TestPrintKeptCleaned_SaysWhatAScuttleLeavesAndHowToDeleteIt(t *testing.T) {
	kept := []keptCleaned{
		{upload: uploadAt{prefix: "x//y", id: "V"}, root: "x/y/uploads/V/", objects: map[string]listedObject{
			"x/y/uploads/V/files/a.txt": {size: 10}, "x/y/uploads/V/files/b.txt": {size: 20}}},
		{upload: uploadAt{prefix: "x//y", id: "W"}, root: "x/y/uploads/W/", err: errors.New("api error AccessDenied")},
		{upload: uploadAt{prefix: "my data//y", id: "S"}, root: "my data/y/uploads/S/", objects: map[string]listedObject{
			"my data/y/uploads/S/files/c.txt": {size: 5}}},
	}
	for _, budget := range []bool{false, true} {
		t.Run(fmt.Sprintf("budget store %t", budget), func(t *testing.T) {
			var out bytes.Buffer
			printKeptCleaned(&out, "b", kept, budget)
			got := out.String()
			t.Log(got)
			assert.Contains(t, got, "scuttle doesn't delete them")
			assert.Contains(t, got, `upload "V" (s3://b/x//y): 2 objects (30 B) under s3://b/x/y/uploads/V/`)
			first := "To delete them, before this scuttle: cargoship scuttle --bucket b --prefix x/y/uploads/V/\n"
			assert.Contains(t, got, first, "the root's scuttle comes first")
			assert.Contains(t, got, "Scuttle each root first: once this scuttle deletes an upload's manifest, nothing names its files there.")
			assert.Contains(t, got, "To delete them, before this scuttle: cargoship scuttle --bucket b --prefix 'my data/y/uploads/S/'\n")
			assert.Contains(t, got, `upload "W" (s3://b/x//y): its root s3://b/x/y/uploads/W/ can't be listed: api error AccessDenied`)
			assert.NotContains(t, got, "--prefix x/y/uploads/W/", "no command deletes what can't be listed")
			after := "After it: that scuttle, then cargoship budget reconcile --location s3://b/x//y --apply\n"
			if !budget {
				assert.NotContains(t, got, "budget reconcile")
				assert.NotContains(t, got, "budget entry")
				return
			}
			assert.Contains(t, got, after)
			assert.Less(t, strings.Index(got, first), strings.Index(got, after), "the root first, the reconcile after")
			assert.Contains(t, got, "After it: that scuttle, then cargoship budget reconcile --location 's3://b/my data//y' --apply\n")
			// #2136: a reconcile holds the entry while the root holds objects.
			assert.Contains(t, got, "This scuttle then closes each upload's budget entry. After it, "+
				"`cargoship budget reconcile --apply` keeps an\n   upload's entry open while its root there holds objects, "+
				"and closes it once that root's scuttle deletes them.\n")
			assert.NotContains(t, got, "stay billed", "a reconcile no longer closes the entry while they are stored")
		})
	}
	var out bytes.Buffer
	printKeptCleaned(&out, "b", kept[1:2], true)
	assert.NotContains(t, out.String(), "Scuttle each root first", "no root is named to scuttle")
	assert.Equal(t, "3 objects (35 B) of 2 uploads, under the prefix with its // or . or .. collapsed (see above); "+
		"1 more upload's root there can't be listed", leftStoredLine(kept))
	assert.Empty(t, leftStoredLine(nil))
}

// scuttle2135 is a scuttle of sweep in f's bucket b, as `scuttle` makes one,
// with what S3 confirms deleted recorded in the budget store: it returns what
// it said on stdout and stderr.
func scuttle2135(t *testing.T, f *fakeBuckets, sweep string) (out, errOut string) {
	t.Helper()
	ctx := context.Background()
	before, err := listObjectsUnder(ctx, f, "b", []string{sweep})
	require.NoError(t, err)
	deleted := slices.Sorted(maps.Keys(before)) // every object under sweep, and nothing else
	kept := cleanedRootsKept(ctx, f, "b", sweep, maps.Keys(before))
	var o, e bytes.Buffer
	rec := listBeforeSweep(ctx, &e, f, "b", sweep, cost.CloseScuttle, before, bindKeptCleaned(ctx, f, "b", before, kept))
	assert.Equal(t, deleted, slices.Sorted(maps.Keys(before)), "the sweep's listing isn't changed")
	removeObjects(f, "b", deleted)
	rec.record(ctx, &o, &e, deleted)
	return o.String(), e.String()
}

// record2135 records upload id in the budget store, n bytes in objects
// objects at s3://b/x//y.
func record2135(t *testing.T, id string, n, objects int64) {
	t.Helper()
	mgr, err := loadCostManager(context.Background())
	require.NoError(t, err)
	require.NoError(t, mgr.RecordCompletedUploadByClass(context.Background(), id, []cost.ClassUsage{{
		StorageClass: cargoconfig.StorageClassStandard, SizeBytes: n, StoredBytes: n, Objects: objects,
		Location: "s3://b/x//y"}}, "us-east-1", id, "p", nil))
}

// openEntries2135 is upload id's accrual entries that are open.
func openEntries2135(t *testing.T, id string) []cost.AccrualEntry {
	t.Helper()
	return slices.DeleteFunc(accrualEntryOf(t, id), func(e cost.AccrualEntry) bool {
		_, closed := e.ClosedAt()
		return closed
	})
}

// TestScuttleRecord_KeepsADirectUploadsEntryOpenOnItsFilesUnderTheCleanedPrefix
// pins #2135's budget record. A scuttle of x//y deleted V's manifest, and
// all V stored under x//y, and found nothing of V left there, so it closed
// V's entry whole, though its files under the prefix cleaned, x/y, are
// stored and billed still: that errs low. It counts them now as a delete
// does (#2110): the files V's manifest records there, all or none, left, so
// its entry stays open on them. An upload whose manifest it can't read, or
// that records a key it can't count, while its root there holds objects, is
// left out of the record, warned of. A root that holds the manifest of the
// upload stored there holds that upload's files (#2088 review, H1).
func TestScuttleRecord_KeepsADirectUploadsEntryOpenOnItsFilesUnderTheCleanedPrefix(t *testing.T) {
	const (
		own = "x//y/uploads/V/manifest.json.gz"
		a   = "x/y/uploads/V/files/a.txt"
		b   = "x/y/uploads/V/files/b.txt"
	)
	at := time.Now().Add(-time.Hour)
	for _, tc := range []struct {
		name string
		// files is what V's manifest records, each key's size: those stored.
		files map[string]int64
		// besides is what is stored beside them.
		besides map[string]int64
		// records is a key V's manifest records too, which isn't stored.
		records string
		unread  bool // V's manifest has no body: a GET of it answers NoSuchKey
		denied  bool // S3 denies listing V's root under the prefix cleaned
		partial bool // V's root under x//y holds its partial manifest alone, as an interrupted upload leaves
		// want is V's close: nil for none, the entry left open whole.
		want  *cost.AccrualClose
		warns string
	}{
		{name: "its files all under the cleaned prefix", files: map[string]int64{a: 10, b: 20}},
		{name: "its files under both roots, as a resume stores them (#2103)",
			files: map[string]int64{a: 10, "x//y/uploads/V/files/c.txt": 20},
			want:  &cost.AccrualClose{StoredBytes: 20, Objects: 1, RemainingBytes: 10, RemainingObjects: 1}},
		{name: "a manifest it can't read", files: map[string]int64{a: 10, b: 20}, unread: true,
			warns: `read the manifest "s3://b/x//y/uploads/V/manifest.json.gz": NoSuchKey`},
		{name: "a manifest that records a key shaped like a chunk there", files: map[string]int64{a: 10, b: 20},
			records: "x/y/uploads/V/shard-0/chunk-0.tar.zst",
			warns:   `which is shaped like an upload's own object, a chunk's or a manifest's`},
		{name: "a partial manifest alone", files: map[string]int64{a: 10, b: 20}, partial: true,
			warns: `and no manifest of it that can be read tells which are its own`},
		{name: "S3 denies listing that root", files: map[string]int64{a: 10, b: 20}, denied: true,
			warns: `where a direct upload before v0.52.0 stored its files, failed: list "s3://b/x/y/uploads/V/": api error AccessDenied`},
		{name: "stored since #2052", files: map[string]int64{"x//y/uploads/V/files/a.txt": 10, "x//y/uploads/V/files/b.txt": 20},
			want: &cost.AccrualClose{Whole: true}},
		{name: "another upload's manifest in that root", files: map[string]int64{a: 10, b: 20},
			besides: map[string]int64{"x/y/uploads/V/manifest.json.gz": 1}, want: &cost.AccrualClose{Whole: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reconcileStore(t)
			m := &manifest.Manifest{Version: manifest.ManifestVersion, UploadID: "V", Bucket: "b", Prefix: "x//y", SourcePath: "/src"}
			f := &fakeBuckets{pageSize: 1, deniedPrefixes: map[string]bool{}}
			if tc.denied {
				f.deniedPrefixes["b/x/y/uploads/V/"] = true
			}
			for _, k := range slices.Sorted(maps.Keys(tc.files)) {
				m.Files = append(m.Files, manifest.FileEntry{Path: "/src/" + k[len(k)-5:], S3Key: k, Size: tc.files[k]})
				f.put("b", k, tc.files[k], s3types.ObjectStorageClassStandard, at)
			}
			if tc.records != "" {
				m.Files = append(m.Files, manifest.FileEntry{Path: "/src/shard-0/chunk-0.tar.zst", S3Key: tc.records, Size: 5})
			}
			for k, n := range tc.besides {
				f.put("b", k, n, s3types.ObjectStorageClassStandard, at)
			}
			switch {
			case tc.partial:
				f.put("b", "x//y/uploads/V/manifest.partial.json.gz", 100, s3types.ObjectStorageClassStandard, at)
			case tc.unread:
				f.put("b", own, 100, s3types.ObjectStorageClassStandard, at)
			default:
				storeManifest2095(t, f, own, m)
			}
			record2135(t, "V", 30, 2)

			out, errOut := scuttle2135(t, f, "x//y/")
			t.Log(out, errOut)

			vs := accrualEntryOf(t, "V")
			require.Len(t, vs, 1)
			if tc.want == nil {
				assert.Empty(t, vs[0].Closes, "V's entry stays open whole: its files are stored")
			} else {
				require.Len(t, vs[0].Closes, 1)
				c := vs[0].Closes[0]
				if tc.want.Whole {
					assert.True(t, c.Whole, "V's entry is closed whole: none of V is stored")
				} else {
					assert.Equal(t, *tc.want, cost.AccrualClose{Whole: c.Whole, StoredBytes: c.StoredBytes, Objects: c.Objects,
						RemainingBytes: c.RemainingBytes, RemainingObjects: c.RemainingObjects})
				}
			}
			if tc.warns == "" {
				assert.NotContains(t, errOut, "doesn't record")
				return
			}
			assert.Contains(t, errOut, `The budget store doesn't record this deletion of upload "V"`)
			assert.Contains(t, errOut, `"s3://b/x/y/uploads/V/"`, "it names the root under the prefix cleaned")
			assert.Contains(t, errOut, tc.warns)
			// #2136: with V's manifest deleted, a reconcile holds V's entry
			// while its root under x/y holds objects, or S3 denies listing it.
			if tc.denied { // listCleaned's warning (#2147's)
				assert.Contains(t, errOut, "Its entries stay open. What is left of it there, which no manifest names once the "+
					"upload's is deleted, stays billed: remove it. `cargoship budget reconcile --apply` keeps the entries open while "+
					"that root holds objects, or S3 denies listing it, and closes them once nothing of the upload is stored there or "+
					"under its location.")
			} else {
				assert.Contains(t, errOut, "Its entry stays open as it is. What its root under the prefix cleaned holds, which no "+
					"manifest names once the upload's is deleted, stays billed: scuttle that root. `cargoship budget reconcile "+
					"--apply` keeps the entry open while that root holds objects, or S3 denies listing it, and closes it once nothing "+
					"of the upload is stored there or under its location.")
			}
			assert.NotContains(t, errOut, "closes it once nothing of the upload is stored under its location, while",
				"a reconcile no longer closes the entry while what is left there is stored")
			assert.NotContains(t, errOut, "closes them once nothing of the upload is stored under its location, while")
		})
	}
}

// TestScuttleAdvice_TheRootFirstClosesTheEntry pins the advice #2135's
// notice gives, and the order it gives it in (#2150 review, M1). V's
// manifest under x//y is all that names its files under the prefix cleaned,
// x/y/uploads/V/.
//   - A scuttle of that root first leaves the manifest, and records its
//     deletion at s3://b/x/y, which closes no entry recorded at s3://b/x//y
//     (cost.AccrualDeletion.Location). The scuttle of x//y then finds the
//     root empty, and closes V's entry whole.
//   - A scuttle of x//y first deletes the manifest. The root's scuttle after
//     it closes nothing, as above, and a reconcile at s3://b/x//y then, which
//     finds none of V stored, closes it.
//   - A reconcile before the root's scuttle finds nothing of V at
//     s3://b/x//y either. It closed V's entry as gone while its files were
//     stored, billed. #2136: it holds the entry, unmeasured, while V's root
//     under the prefix cleaned holds objects, as it does after a prune, and
//     names that root. A reconcile after the root's scuttle closes it.
func TestScuttleAdvice_TheRootFirstClosesTheEntry(t *testing.T) {
	const (
		own  = "x//y/uploads/V/manifest.json.gz"
		a    = "x/y/uploads/V/files/a.txt"
		b    = "x/y/uploads/V/files/b.txt"
		root = "x/y/uploads/V/"
	)
	reconcile := func(t *testing.T, f *fakeBuckets) {
		t.Helper()
		rep, err := reconcileRun(t, f, reconcileOptions{locations: []string{"s3://b/x//y"}, apply: true})
		require.NoError(t, err, rep)
		t.Log(rep)
		if len(f.objects["b"]) > 0 { // V's files, under x/y
			assert.Contains(t, rep, heldV2136, "the reconcile holds V's entry, and names its root under the prefix cleaned")
		}
	}
	at := time.Now().Add(-time.Hour)
	for _, tc := range []struct {
		name string
		// steps are the scuttles, by prefix, and reconciles ("") in order.
		steps []string
		// stored is how many of V's files are stored after them.
		stored int
		// open is whether V's entry is open after them.
		open bool
	}{
		{name: "the root, then x//y, as the notice says", steps: []string{root, "x//y/"}},
		{name: "x//y, then the root, then a reconcile, as the notice says after it", steps: []string{"x//y/", root, ""}},
		{name: "x//y, then a reconcile: it holds the entry while V's files are stored", steps: []string{"x//y/", ""}, stored: 2,
			open: true},
		{name: "x//y, a reconcile, the root, then a reconcile: that closes it", steps: []string{"x//y/", "", root, ""}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reconcileStore(t)
			f := &fakeBuckets{pageSize: 1}
			f.put("b", a, 10, s3types.ObjectStorageClassStandard, at)
			f.put("b", b, 20, s3types.ObjectStorageClassStandard, at)
			storeManifest2095(t, f, own, &manifest.Manifest{Version: manifest.ManifestVersion, UploadID: "V", Bucket: "b",
				Prefix: "x//y", SourcePath: "/src",
				Files: []manifest.FileEntry{{Path: "/src/a.txt", S3Key: a, Size: 10}, {Path: "/src/b.txt", S3Key: b, Size: 20}}})
			record2135(t, "V", 30, 2)

			for i, step := range tc.steps {
				if step == "" {
					reconcile(t, f)
					continue
				}
				out, errOut := scuttle2135(t, f, step)
				t.Log(step, out, errOut)
				if i < len(tc.steps)-1 {
					require.Len(t, openEntries2135(t, "V"), 1, "V's entry stays open after the scuttle of %s: V is stored still", step)
				}
			}
			assert.Len(t, f.objects["b"], tc.stored)
			if tc.open {
				assert.Len(t, openEntries2135(t, "V"), 1, "V's entry stays open: its files are stored")
				return
			}
			assert.Empty(t, openEntries2135(t, "V"), "V's entry is closed")
		})
	}
}
