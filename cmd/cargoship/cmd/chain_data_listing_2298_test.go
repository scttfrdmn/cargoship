package cmd

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeLister2298 is a bucket of keys that answers ListObjectsV2 as S3 does,
// 1,000 keys a page by default, and counts each LIST by its prefix. A
// prefix deny refuses is AccessDenied.
type fakeLister2298 struct {
	keys  []string // sorted
	lists map[string]int
	deny  func(prefix string) bool
}

func newFakeLister2298(keys ...string) *fakeLister2298 {
	slices.Sort(keys)
	return &fakeLister2298{keys: keys, lists: map[string]int{}}
}

func (f *fakeLister2298) ListObjectsV2(_ context.Context, in *s3.ListObjectsV2Input, _ ...func(*s3.Options)) (*s3.ListObjectsV2Output, error) {
	p := aws.ToString(in.Prefix)
	f.lists[p]++
	if f.deny != nil && f.deny(p) {
		return nil, &smithy.GenericAPIError{Code: "AccessDenied", Message: "Access Denied"}
	}
	after := aws.ToString(in.StartAfter)
	if t := aws.ToString(in.ContinuationToken); t != "" {
		after = t
	}
	limit := int(aws.ToInt32(in.MaxKeys))
	if limit == 0 {
		limit = 1000
	}
	out := &s3.ListObjectsV2Output{}
	for _, k := range f.keys {
		if !strings.HasPrefix(k, p) || k <= after {
			continue
		}
		if len(out.Contents) == limit {
			out.IsTruncated = aws.Bool(true)
			out.NextContinuationToken = out.Contents[len(out.Contents)-1].Key
			break
		}
		out.Contents = append(out.Contents, types.Object{Key: aws.String(k), Size: aws.Int64(1)})
	}
	return out, nil
}

// total is how many LISTs were made.
func (f *fakeLister2298) total() int {
	n := 0
	for _, c := range f.lists {
		n += c
	}
	return n
}

// TestChainObjectsStored_FindsWhatEachRootsListingFinds pins #2298: one
// listing of the uploads tree, and one of the legacy tree, find the objects
// a listing of each root finds, and miss the one that is gone, in 2 LISTs
// for 30 roots where a listing of each root and its legacy twin made 60.
func TestChainObjectsStored_FindsWhatEachRootsListingFinds(t *testing.T) {
	var keys, stored []string
	for i := range 30 {
		k := fmt.Sprintf("p/uploads/20261214-%04x/files/f%02d.dat", 0x1000+i*7, i)
		keys = append(keys, k, "p//uploads/"+strings.TrimPrefix(k, "p/uploads/"))
		if i != 17 {
			stored = append(stored, k)
		}
	}
	stored = append(stored, "p/uploads/20261214-9999/files/newer.dat", "p/uploads/20261213-0001/files/older.dat")
	f := newFakeLister2298(stored...)
	found, err := chainObjectsStored(context.Background(), f, "b", "p", keys)
	require.NoError(t, err)
	for i := range 30 {
		k := fmt.Sprintf("p/uploads/20261214-%04x/files/f%02d.dat", 0x1000+i*7, i)
		_, ok := found[k]
		assert.Equal(t, i != 17, ok, "%s", k)
	}
	assert.Len(t, found, 29)
	assert.Equal(t, map[string]int{"p/uploads/": 1, "p//uploads/": 1}, f.lists)

	per := newFakeLister2298(stored...)
	want, _, err := existingObjects(context.Background(), per, "b", "p", keys, nil)
	require.NoError(t, err)
	assert.Equal(t, want, found, "what a listing of each root finds")
	assert.Equal(t, 60, per.total(), "a listing of each root and its twin")
}

// TestChainObjectsStored_ALegacyTwinIsFound: an object a release before
// #1012 stored at the //uploads/ twin is found there, as before (#2298).
func TestChainObjectsStored_ALegacyTwinIsFound(t *testing.T) {
	keys := []string{"p/uploads/a/files/x", "p//uploads/a/files/x", "p/uploads/b/files/y", "p//uploads/b/files/y"}
	f := newFakeLister2298("p//uploads/a/files/x", "p/uploads/b/files/y")
	found, err := chainObjectsStored(context.Background(), f, "b", "p", keys)
	require.NoError(t, err)
	assert.Equal(t, existingSet{"p//uploads/a/files/x": 1, "p/uploads/b/files/y": 1}, found)
}

// TestChainObjectsStored_OtherUploadsBetweenTheRootsCostABoundedListing: a
// tree holding many objects of other uploads between the roots stops
// listing after as many LISTs as there are roots, and lists each root it
// didn't pass on its own, from where it stopped: it finds what a listing of
// each root finds, at a cost of at most one LIST a root more (#2298).
func TestChainObjectsStored_OtherUploadsBetweenTheRootsCostABoundedListing(t *testing.T) {
	roots := []string{"p/uploads/20261214-1000/", "p/uploads/20261214-5000/", "p/uploads/20261214-9000/"}
	var keys, stored []string
	for i, r := range roots {
		for j := range 1500 {
			k := fmt.Sprintf("%sfiles/%04d", r, j)
			stored = append(stored, k)
			if j%500 == i {
				keys = append(keys, k)
			}
		}
	}
	for i := range 5000 { // another upload's, between the first two roots
		stored = append(stored, fmt.Sprintf("p/uploads/20261214-3000/files/%04d", i))
	}
	gone := keys[len(keys)-1]
	stored = slices.DeleteFunc(stored, func(k string) bool { return k == gone })
	f := newFakeLister2298(stored...)
	found, err := chainObjectsStored(context.Background(), f, "b", "p", keys)
	require.NoError(t, err)
	per := newFakeLister2298(stored...)
	want, _, err := existingObjects(context.Background(), per, "b", "p", keys, nil)
	require.NoError(t, err)
	assert.Equal(t, want, found)
	assert.NotContains(t, found, gone)
	assert.Len(t, found, len(keys)-1)
	assert.LessOrEqual(t, f.total(), per.total()+len(roots), "lists %v; each root: %v", f.lists, per.lists)
	assert.Equal(t, len(roots), f.lists["p/uploads/"], "the tree's listing stops after a LIST a root")
}

// TestChainObjectsStored_ATreeS3DeniesIsListedRootByRoot: a role that may
// list an upload's root but not the tree is asked root by root, as before
// (#2298).
func TestChainObjectsStored_ATreeS3DeniesIsListedRootByRoot(t *testing.T) {
	keys := []string{"p/uploads/a/files/x", "p/uploads/b/files/y"}
	f := newFakeLister2298("p/uploads/a/files/x", "p/uploads/b/files/y")
	f.deny = func(prefix string) bool { return prefix == "p/uploads/" || prefix == "p//uploads/" }
	found, err := chainObjectsStored(context.Background(), f, "b", "p", keys)
	require.NoError(t, err)
	assert.Equal(t, existingSet{"p/uploads/a/files/x": 1, "p/uploads/b/files/y": 1}, found)
	assert.Equal(t, 1, f.lists["p/uploads/a/"])
	assert.Equal(t, 1, f.lists["p/uploads/b/"])

	f.deny = func(string) bool { return true }
	_, err = chainObjectsStored(context.Background(), f, "b", "p", keys)
	assert.True(t, isAccessDenied(err), "a role that may list neither is refused, as before: %v", err)
}
