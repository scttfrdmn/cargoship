package cmd

import (
	"crypto/sha256"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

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
