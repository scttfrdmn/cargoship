package cmd

import (
	"context"
	"sort"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/manifestcache"
)

// objectLister2012 answers a "/"-delimited listing of the objects it holds,
// as S3 does: those directly under the prefix asked for, and the next level
// of the rest as common prefixes. It counts the requests. heads are the
// ETags a HEAD gives of the objects, by key, as a store's that lists none
// may (#2070); with none, a HEAD is denied.
type objectLister2012 struct {
	objects  map[string]manifest.ObjectStamp
	requests *int
	heads    map[string]string
}

func (l objectLister2012) HeadObject(_ context.Context, in *s3.HeadObjectInput, _ ...func(*s3.Options)) (*s3.HeadObjectOutput, error) {
	*l.requests++
	k := aws.ToString(in.Key)
	switch etag, ok := l.heads[k]; {
	case l.heads == nil:
		return nil, &smithy.GenericAPIError{Code: "AccessDenied", Message: "Access Denied"}
	case !ok:
		return nil, &types.NotFound{}
	default:
		return &s3.HeadObjectOutput{ETag: aws.String(etag), ContentLength: aws.Int64(l.objects[k].Size)}, nil
	}
}

func (l objectLister2012) ListObjectsV2(_ context.Context, in *s3.ListObjectsV2Input, _ ...func(*s3.Options)) (*s3.ListObjectsV2Output, error) {
	*l.requests++
	out := &s3.ListObjectsV2Output{}
	p := aws.ToString(in.Prefix)
	dirs := make(map[string]bool)
	keys := make([]string, 0, len(l.objects))
	for k := range l.objects {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		rest, ok := strings.CutPrefix(k, p)
		if !ok {
			continue
		}
		if dir, _, nested := strings.Cut(rest, "/"); nested {
			if !dirs[dir] {
				dirs[dir] = true
				out.CommonPrefixes = append(out.CommonPrefixes, types.CommonPrefix{Prefix: aws.String(p + dir + "/")})
			}
			continue
		}
		st := l.objects[k]
		out.Contents = append(out.Contents, types.Object{Key: aws.String(k), Size: aws.Int64(st.Size), ETag: aws.String(st.ETag)})
	}
	return out, nil
}

// TestGoneUploads_UnchainedVersions pins #2012's rule, version by version.
// The cache entry records the chain h → m → g → o, newest first. The
// dataset as cached reads files from h and o only; a restore reads every
// version's manifest. A version of the chain that holds no object is
// deleted unless a prune compacted a version newer than it, as the
// compaction's backup beside a rewritten manifest shows, and a version with
// no manifest between it and the newest that has one is named too.
func TestGoneUploads_UnchainedVersions(t *testing.T) {
	const prefix = "p"
	up := manifest.UploadsPrefix(prefix)
	mkey := func(id string) string { return up + id + "/" + manifest.ManifestFileNameGZ }
	stamp := func(id string) manifest.ObjectStamp {
		return manifest.ObjectStamp{Key: mkey(id), Size: 100, ETag: `"` + id + `-v1"`}
	}
	chunk := func(id string) string { return up + id + "/chunks/c-000.tar.zst" }
	stored := func(ids ...string) map[string]manifest.ObjectStamp {
		objects := make(map[string]manifest.ObjectStamp)
		for _, id := range ids {
			objects[mkey(id)] = stamp(id)
			objects[chunk(id)] = manifest.ObjectStamp{Key: chunk(id), Size: 1 << 20, ETag: `"c"`}
		}
		return objects
	}
	compacted := func(objects map[string]manifest.ObjectStamp, id string) {
		objects[mkey(id)+preCompactBackupSuffix] = manifest.ObjectStamp{Key: mkey(id) + preCompactBackupSuffix, Size: 100,
			ETag: `"` + id + `-v1"`}
		objects[mkey(id)] = manifest.ObjectStamp{Key: mkey(id), Size: 400, ETag: `"` + id + `-compacted"`}
	}
	chain := []string{"h", "m", "g", "o"}
	stamps := map[string]manifest.ObjectStamp{"h": stamp("h"), "m": stamp("m"), "g": stamp("g"), "o": stamp("o")}
	cached := &manifest.Manifest{UploadID: "h", Prefix: prefix, Files: []manifest.FileEntry{
		{Path: "a.txt", S3Key: up + "h/files/a.txt"}, {Path: "b.txt", S3Key: up + "o/files/b.txt"}}}

	tests := []struct {
		name    string
		objects func() map[string]manifest.ObjectStamp
		chain   []string
		want    []string
		// cut is the chain for the entry to record (#2016 review, item 1).
		cut []string
	}{
		{"every version is stored", func() map[string]manifest.ObjectStamp { return stored("h", "m", "g", "o") }, chain, nil, nil},
		{"a version is deleted", func() map[string]manifest.ObjectStamp { return stored("h", "m", "o") }, chain, []string{"g"}, nil},
		{"and one between has no manifest", func() map[string]manifest.ObjectStamp {
			objects := stored("h", "m", "o")
			delete(objects, mkey("m"))
			return objects
		}, chain, []string{"g", "m"}, nil},
		{"a prune compacted a newer version", func() map[string]manifest.ObjectStamp {
			objects := stored("h", "m", "o")
			delete(objects, mkey("m"))
			delete(objects, mkey("o"))
			compacted(objects, "h")
			return objects
		}, chain, nil, []string{"h"}},
		{"a prune interrupted before the rewrite", func() map[string]manifest.ObjectStamp {
			objects := stored("h", "m", "o")
			objects[mkey("h")+preCompactBackupSuffix] = stamp("h")
			return objects
		}, chain, []string{"g"}, nil},
		{"a version older than the one compacted", func() map[string]manifest.ObjectStamp {
			objects := stored("h", "g", "o")
			compacted(objects, "g")
			return objects
		}, chain, []string{"m"}, nil},
		{"the entry records no chain", func() map[string]manifest.ObjectStamp { return stored("h", "o") }, nil, nil, nil},
		{"the chain doesn't start at the version", func() map[string]manifest.ObjectStamp { return stored("h", "o") },
			[]string{"x", "m"}, nil, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			requests := 0
			l := objectLister2012{objects: tt.objects(), requests: &requests}
			gone, links, err := goneUploads(context.Background(), l, "b", prefix, cached,
				manifestcache.Recorded{Chain: tt.chain, Stamps: stamps}, nil)
			require.NoError(t, err)
			require.NoError(t, links.err)
			assert.Empty(t, gone, "the dataset reads files from h and o, which are stored")
			assert.Equal(t, tt.want, links.unchained)
			assert.Equal(t, tt.cut, links.cut)
		})
	}

	// #2016 review, item 5: a listing of the chain S3 denies is its own
	// error, and the versions #1643 found deleted stand beside it.
	requests := 0
	objects := stored("h", "m")
	gone, links, err := goneUploads(context.Background(), denyRoots2012{objectLister2012{objects: objects,
		requests: &requests}, up}, "b", prefix, cached, manifestcache.Recorded{Chain: chain, Stamps: stamps}, nil)
	require.NoError(t, err, "the listing of the roots isn't denied")
	assert.Equal(t, []string{"o"}, gone, "the dataset reads b.txt from o, which is deleted")
	assert.True(t, isAccessDenied(links.err), "links.err = %v, want the denial of the listing of h's root", links.err)
	assert.Empty(t, links.unchained)

	// Nothing more is listed while every version of the chain holds an
	// object: the two listings of goneUploads' roots.
	requests = 0
	_, _, err = goneUploads(context.Background(), objectLister2012{objects: stored("h", "m", "g", "o"), requests: &requests},
		"b", prefix, cached, manifestcache.Recorded{Chain: chain, Stamps: stamps}, nil)
	require.NoError(t, err)
	assert.Equal(t, 2, requests)
}

// denyRoots2012 is objectLister2012 with each listing of a version's root
// under up, uploads/<id>/, denied.
type denyRoots2012 struct {
	objectLister2012
	up string
}

func (l denyRoots2012) ListObjectsV2(ctx context.Context, in *s3.ListObjectsV2Input, opts ...func(*s3.Options)) (*s3.ListObjectsV2Output, error) {
	if id, ok := strings.CutPrefix(aws.ToString(in.Prefix), l.up); ok && id != "" {
		return nil, &smithy.GenericAPIError{Code: "AccessDenied", Message: "Access Denied"}
	}
	return l.objectLister2012.ListObjectsV2(ctx, in, opts...)
}
