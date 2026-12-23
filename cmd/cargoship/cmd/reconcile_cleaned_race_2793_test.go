package cmd

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"slices"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// raceBuckets2793 is f, but for the first listing of at, before which it
// calls race: what changes in the bucket between a run's listings. A
// listing of reverse gives each page's objects in reverse order, as a store
// that orders a broad prefix otherwise than a narrow one may.
type raceBuckets2793 struct {
	*fakeBuckets
	at, reverse string
	race        func()
}

// ListObjectsV2 lists r's fakeBuckets, calling race first on the first
// listing of r.at.
func (r *raceBuckets2793) ListObjectsV2(ctx context.Context, in *s3.ListObjectsV2Input, opts ...func(*s3.Options)) (
	*s3.ListObjectsV2Output, error) {
	if r.race != nil && aws.ToString(in.Prefix) == r.at {
		r.race()
		r.race = nil
	}
	out, err := r.fakeBuckets.ListObjectsV2(ctx, in, opts...)
	if err == nil && r.reverse != "" && aws.ToString(in.Prefix) == r.reverse {
		slices.Reverse(out.Contents)
	}
	return out, err
}

// lister is r as a reconcileLister, in us-east-1.
func (r *raceBuckets2793) lister() reconcileLister {
	return func(context.Context, string) (reconcileClient, func() string, error) {
		return r, func() string { return "us-east-1" }, nil
	}
}

// TestBudgetReconcile_AFileChangedBetweenTheListingsLeavesXYWhole pins
// #2793. A run that lists s3://b/x//y and s3://b/x/y takes what the x//y
// listing counted of upload V's files under x/y/uploads/V/ out of the x/y
// listing (leaveCleanedCounted, #2110 item 2). It subtracted class totals,
// and never checked that the objects the x//y listing counted were ones
// the x/y listing listed. The two listings aren't atomic, and the run lists
// x/y first. A file stored between them, resized, or moved to another
// class, was taken out of x/y's listing all the same, and V's other
// objects there, c.txt and d.txt beside its files/, covered the
// difference. With V's entry placed at x/y and another at x//y that stands
// for the files (#2480), --apply cut the entry at x/y, as counted twice,
// below what is stored there beside the files, which errs low. x/y's
// listing is cut now only where the two listings found the same objects in
// V's root there, at the same sizes and in the same classes (rootSums);
// otherwise it is left whole, which errs high, as the #2110 double count
// did.
func TestBudgetReconcile_AFileChangedBetweenTheListingsLeavesXYWhole(t *testing.T) {
	std, ia := s3types.ObjectStorageClassStandard, s3types.ObjectStorageClassStandardIa
	const besideC, besideD = "x/y/uploads/V/c.txt", "x/y/uploads/V/d.txt"
	for _, tc := range []struct {
		name string
		// stored is b.txt's size before the run, 0 for none, and race what
		// changes between the listings of x/y and x//y, nil for nothing.
		stored int64
		beside s3types.ObjectStorageClass // c.txt's and d.txt's class
		race   func(f *fakeBuckets, at time.Time)
		// reversed lists x/y's uploads/ in one page, in reverse order.
		reversed bool
		// xxy is what V's entry at x//y counts, 30 B in 2 objects unless set.
		xxy int64
		// after is V's open sizes at x/y after the run, by class, nil for as
		// they were before it.
		after map[string]int64
	}{
		{name: "nothing changed between them", stored: 20, beside: std,
			after: map[string]int64{"s3://b/x/y STANDARD": 45}},
		// The review of #2858: a proof that took the listings' order counted
		// the same objects, given in another order, as others.
		{name: "nothing changed, x/y listed in another order", stored: 20, beside: std, reversed: true,
			after: map[string]int64{"s3://b/x/y STANDARD": 45}},
		{name: "a file stored between them", beside: std, race: func(f *fakeBuckets, at time.Time) {
			f.put("b", fileB2136, 20, std, at)
		}},
		// The entry at x//y stands for the files as they are once resized.
		{name: "a file resized between them", stored: 20, beside: std, xxy: 50, race: func(f *fakeBuckets, _ time.Time) {
			resize2793(t, f, fileB2136, 35)
		}},
		{name: "a file moved to another class between them", stored: 20, beside: ia, race: func(f *fakeBuckets, _ time.Time) {
			reclass2480(t, f, fileB2136, ia)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reconcileStore(t)
			at := time.Now().Add(-48 * time.Hour)
			f := &fakeBuckets{pageSize: 1}
			if tc.reversed {
				f.pageSize = 100
			}
			f.put("b", fileA2136, 10, std, at)
			if tc.stored > 0 {
				f.put("b", fileB2136, tc.stored, std, at)
			}
			f.put("b", besideC, 40, tc.beside, at)
			f.put("b", besideD, 5, tc.beside, at)
			storeManifest2095(t, f, ownV2136, manifestV2136())
			// V's entry placed at x/y by a run that lists it alone, and a
			// second one at x//y that stands for the files (#2480).
			recordV2136(t, "")
			out, err := reconcileRun(t, f, reconcileOptions{apply: true, locations: []string{"s3://b/x/y"}})
			require.NoError(t, err, out)
			require.NotEmpty(t, entriesAt2480(t, "s3://b/x/y"), out)
			require.Empty(t, entriesAt2480(t, ""), "V's entry is placed at x/y: %s", out)
			recordV2480(t, "s3://b/x//y", cargoconfig.StorageClassStandard, cmp.Or(tc.xxy, 30))
			before := openSizes2480(t)

			r := &raceBuckets2793{fakeBuckets: f, at: "x//y/uploads/"}
			if tc.reversed {
				r.reverse = "x/y/uploads/"
			}
			if tc.race != nil {
				r.race = func() { tc.race(f, at) }
			}
			f.listed = nil
			var buf bytes.Buffer
			err = runBudgetReconcile(context.Background(), &buf, "", reconcileOptions{apply: true,
				locations: []string{"s3://b/x/y", "s3://b/x//y"}}, r.lister())
			out = buf.String()
			require.NoError(t, err, out)
			xy, xxy := slices.Index(f.listed, "b/x/y/uploads/"), slices.Index(f.listed, "b/x//y/uploads/")
			require.True(t, xy >= 0 && xxy > xy, "the run lists x/y before x//y, or the test tests no race: %v", f.listed)

			got := map[string]int64{}
			for k, n := range openSizes2480(t) {
				if k != "s3://b/x//y STANDARD" {
					got[k] = n
				}
			}
			want := tc.after
			if want == nil {
				want = map[string]int64{}
				for k, n := range before {
					if k != "s3://b/x//y STANDARD" {
						want[k] = n
					}
				}
				assert.NotContains(t, out, "counted_twice", "x/y's listing is left whole")
			}
			assert.Equal(t, want, got, "V's entry at x/y is never cut below what is stored there beside its files: %s", out)
		})
	}
}

// TestBudgetReconcile_ARaceAdoptsNothingAtXXYForAPlacedUpload pins the
// review of #2858, finding 2. V's entry is placed at s3://b/x/y, where its
// files are, and it has none at s3://b/x//y. A run whose listings of the
// two don't prove they found the same objects in V's root at x/y leaves
// x/y's listing whole, but the x//y listing counted V's files there with
// nothing saying they are kept at x/y (FilesAt), so --apply --adopt opened
// an entry at x//y for them. The next run then counted them twice, and cut
// x/y's entry for the entry at x//y, which moved them there, and restarted
// an IA class's minimum. V is held at x//y for that run instead, where
// none of it is counted, and the warning says why: the files stay counted
// at x/y alone, once, on that run and the next.
func TestBudgetReconcile_ARaceAdoptsNothingAtXXYForAPlacedUpload(t *testing.T) {
	std := s3types.ObjectStorageClassStandard
	for _, tc := range []struct {
		name string
		// stored is b.txt's size before the run, 0 for none.
		stored int64
		race   func(f *fakeBuckets, at time.Time)
		// next is V's open sizes once the next run, which nothing races,
		// is done.
		next map[string]int64
	}{
		{name: "a file stored between them", race: func(f *fakeBuckets, at time.Time) {
			f.put("b", fileB2136, 20, std, at)
		}, next: map[string]int64{"s3://b/x/y STANDARD": 30}},
		{name: "a file resized between them", stored: 20, race: func(f *fakeBuckets, _ time.Time) {
			resize2793(t, f, fileB2136, 35)
		}, next: map[string]int64{"s3://b/x/y STANDARD": 45}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reconcileStore(t)
			at := time.Now().Add(-48 * time.Hour)
			f := &fakeBuckets{pageSize: 1}
			f.put("b", fileA2136, 10, std, at)
			if tc.stored > 0 {
				f.put("b", fileB2136, tc.stored, std, at)
			}
			storeManifest2095(t, f, ownV2136, manifestV2136())
			recordV2136(t, "")
			out, err := reconcileRun(t, f, reconcileOptions{apply: true, locations: []string{"s3://b/x/y"}})
			require.NoError(t, err, out)
			require.NotEmpty(t, entriesAt2480(t, "s3://b/x/y"), out)
			require.Empty(t, entriesAt2480(t, ""), "V's entry is placed at x/y: %s", out)
			before := openSizes2480(t)

			r := &raceBuckets2793{fakeBuckets: f, at: "x//y/uploads/", race: func() { tc.race(f, at) }}
			both := reconcileOptions{apply: true, adopt: true, project: "p", locations: []string{"s3://b/x/y", "s3://b/x//y"}}
			var buf, warn bytes.Buffer
			both.stderr = &warn
			err = runBudgetReconcile(context.Background(), &buf, "", both, r.lister())
			out = buf.String()
			require.NoError(t, err, out)
			assert.Empty(t, entriesAt2480(t, "s3://b/x//y"), "nothing is adopted at x//y on a run that couldn't tell where the files "+
				"are counted: %s", out)
			assert.Equal(t, before, openSizes2480(t), "V's entry at x/y stands as it is: %s", out)
			assert.Contains(t, warn.String(), `upload "V"`, "the warning names the upload held at x//y")
			assert.Contains(t, warn.String(), "between", "and says its root changed between the listings")

			both.stderr = nil
			out, err = reconcileRun(t, f, both)
			require.NoError(t, err, out)
			assert.Equal(t, tc.next, openSizes2480(t), "the next run counts V's files once, at x/y, where its entry is: %s", out)
		})
	}
}

// TestBudgetReconcile_ARaceAdoptsNothingAtXYForAnUploadAtXXY pins the
// review of #2858, round 2, the other side of finding 2. V's one entry is
// at s3://b/x//y, where its manifest is, and stands for its files under
// s3://b/x/y, as it does once a run with --apply measures it (#2110). A
// run whose listings of the two don't prove they found the same objects in
// V's root at x/y left x/y's listing whole, and reported the files there as
// untracked, data no open entry stands for, which the entry at x//y does,
// and with nothing saying why. --adopt opened no entry there for them only
// because it adopts an upload's data where a final manifest of it is
// listed, and one in V's root at x/y takes leaveCounted's earlier exit. V
// is held in x/y's listing for that run, where none of it is counted, and
// the warning says why: the entry at x//y counts the files, as its listing
// finds them, alone, once, on that run and the next.
func TestBudgetReconcile_ARaceAdoptsNothingAtXYForAnUploadAtXXY(t *testing.T) {
	std := s3types.ObjectStorageClassStandard
	for _, tc := range []struct {
		name string
		// stored is b.txt's size before the run, 0 for none.
		stored int64
		race   func(f *fakeBuckets, at time.Time)
		// after is V's open sizes once the run, and the next, are done: the
		// entry at x//y counts the files as its listing found them.
		after map[string]int64
	}{
		{name: "a file stored between them", race: func(f *fakeBuckets, at time.Time) {
			f.put("b", fileB2136, 20, std, at)
		}, after: map[string]int64{"s3://b/x//y STANDARD": 30}},
		{name: "a file resized between them", stored: 20, race: func(f *fakeBuckets, _ time.Time) {
			resize2793(t, f, fileB2136, 35)
		}, after: map[string]int64{"s3://b/x//y STANDARD": 45}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reconcileStore(t)
			at := time.Now().Add(-48 * time.Hour)
			f := &fakeBuckets{pageSize: 1}
			f.put("b", fileA2136, 10, std, at)
			if tc.stored > 0 {
				f.put("b", fileB2136, tc.stored, std, at)
			}
			storeManifest2095(t, f, ownV2136, manifestV2136())
			recordV2136(t, "s3://b/x//y")
			both := reconcileOptions{apply: true, adopt: true, project: "p", locations: []string{"s3://b/x/y", "s3://b/x//y"}}
			out, err := reconcileRun(t, f, both)
			require.NoError(t, err, out)
			require.Equal(t, map[string]int64{"s3://b/x//y STANDARD": 10 + tc.stored}, openSizes2480(t),
				"V's one entry, at x//y, counts its files at x/y: %s", out)

			r := &raceBuckets2793{fakeBuckets: f, at: "x//y/uploads/", race: func() { tc.race(f, at) }}
			var buf, warn bytes.Buffer
			both.stderr = &warn
			err = runBudgetReconcile(context.Background(), &buf, "", both, r.lister())
			out = buf.String()
			require.NoError(t, err, out)
			assert.Empty(t, entriesAt2480(t, "s3://b/x/y"), "nothing is adopted at x/y on a run that couldn't tell where the files "+
				"are counted: %s", out)
			assert.NotContains(t, out, "Untracked", "nor are the files there reported as data no open entry stands for, which the "+
				"entry at x//y does")
			assert.Equal(t, tc.after, openSizes2480(t), "V's entry at x//y counts the files, as its listing found them: %s", out)
			assert.Contains(t, warn.String(), `upload "V"`, "the warning names the upload held at x/y")
			assert.Contains(t, warn.String(), "between", "and says its root changed between the listings")

			both.stderr = nil
			out, err = reconcileRun(t, f, both)
			require.NoError(t, err, out)
			assert.Equal(t, tc.after, openSizes2480(t), "the next run counts V's files once, at x//y, where its entry is: %s", out)
		})
	}
}

// resize2793 stores key, in f's bucket b, again at size, as a PUT over it
// does.
func resize2793(t *testing.T, f *fakeBuckets, key string, size int64) {
	t.Helper()
	for i := range f.objects["b"] {
		if aws.ToString(f.objects["b"][i].Key) == key {
			f.objects["b"][i].Size = aws.Int64(size)
			return
		}
	}
	t.Fatalf("no object %s", key)
}

// sameRoots2793 is n listings' sums, each proving it found the objects the
// others did in the root under x/y of each of ids: the sums of listings
// that nothing changed between (#2793).
func sameRoots2793(n int, ids ...string) []*rootSums {
	key := &rootKey{}
	out := make([]*rootSums, n)
	for i := range out {
		out[i] = newRootSums(key)
		for _, id := range ids {
			out[i].sums[manifest.UploadKey("x/y", id, "")] = sha256.Sum256([]byte(id))
		}
	}
	return out
}

// TestRootSums_ProveOnlyTheSameObjects pins the proof #2793's cut takes:
// two listings' sums of a root are the same only where they found the same
// objects there, at the same sizes and in the same classes, in whatever
// order, and a root that one of them didn't sum proves nothing.
func TestRootSums_ProveOnlyTheSameObjects(t *testing.T) {
	std, ia := s3types.ObjectStorageClassStandard, s3types.ObjectStorageClassStandardIa
	const root, other = "x/y/uploads/V/", "x/y/uploads/W/"
	object := func(key string, size int64, class s3types.ObjectStorageClass) s3types.Object {
		return s3types.Object{Key: aws.String(key), Size: aws.Int64(size), StorageClass: class}
	}
	listed := []s3types.Object{object(root+"files/a.txt", 10, std), object(root+"files/b.txt", 20, ""), object(other+"x", 1, std)}
	key, err := newRootKey()
	require.NoError(t, err)
	sumOf := func(objects ...s3types.Object) *rootSums {
		s := newRootSums(key)
		for _, o := range objects {
			s.addUnder("x/y/uploads/", o)
		}
		return s
	}
	base := sumOf(listed...)
	for _, tc := range []struct {
		name    string
		objects []s3types.Object
		proves  bool
	}{
		{name: "the same objects", objects: listed, proves: true},
		{name: "the same objects, STANDARD named", objects: []s3types.Object{listed[0], object(root+"files/b.txt", 20, std), listed[2]},
			proves: true},
		{name: "another root changed", objects: []s3types.Object{listed[0], listed[1], object(other+"x", 2, std)}, proves: true},
		{name: "an object more", objects: []s3types.Object{listed[0], listed[1], object(root+"files/c.txt", 0, std), listed[2]}},
		{name: "an object fewer", objects: []s3types.Object{listed[0], listed[2]}},
		{name: "another size", objects: []s3types.Object{listed[0], object(root+"files/b.txt", 21, std), listed[2]}},
		{name: "another class", objects: []s3types.Object{listed[0], object(root+"files/b.txt", 20, ia), listed[2]}},
		{name: "another key", objects: []s3types.Object{listed[0], object(root+"files/c.txt", 20, std), listed[2]}},
		// The review of #2858: the same objects, in whatever order a listing
		// gives them, prove each other.
		{name: "the same objects in another order", objects: []s3types.Object{listed[2], listed[1], listed[0]}, proves: true},
		{name: "the root's objects apart", objects: []s3types.Object{listed[0], listed[2], listed[1]}, proves: true},
		{name: "an object twice", objects: []s3types.Object{listed[0], listed[1], listed[1], listed[2]}},
		{name: "the root not summed", objects: []s3types.Object{listed[2]}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := sumOf(tc.objects...)
			assert.Equal(t, tc.proves, base.proves(got, root), "proves")
			assert.Equal(t, tc.proves, got.proves(base, root), "proves, the other way")
		})
	}
	assert.False(t, base.proves(nil, root), "a listing that summed nothing proves nothing")
	assert.False(t, (*rootSums)(nil).proves(base, root), "nor the other way")
	otherKey, err := newRootKey()
	require.NoError(t, err)
	another := newRootSums(otherKey)
	for _, o := range listed {
		another.addUnder("x/y/uploads/", o)
	}
	assert.False(t, base.proves(another, root), "sums under another run's key prove nothing")
	assert.NotEqual(t, base.sums[root], another.sums[root], "and the same objects sum otherwise under it")
	var none *rootSums
	none.add(root, listed[0])
	none.addUnder("x/y/uploads/", listed[0])
	assert.False(t, none.proves(none, root), "a nil rootSums sums nothing")
}
