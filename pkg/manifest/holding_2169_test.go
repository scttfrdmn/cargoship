package manifest

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// manifestObjectNames2169 is every name a release of CargoShip has stored
// one of an upload's manifest objects at, directly in its root: the final
// manifests, plain and encrypted, compressed or not, the partial ones, and a
// compaction's backup.
var manifestObjectNames2169 = []string{
	ManifestFileNameGZ, ManifestFileName, EncryptedManifestFileNameGZ, EncryptedManifestFileName,
	PartialManifestFileNameGZ, PartialEncryptedManifestFileNameGZ, ManifestFileNameGZ + CompactionBackupSuffix,
}

// TestCleanedLeftoverOf_AFileNamedLikeAManifestIsNoManifest pins #2169. A
// direct upload under x//y stored a file of its source,
// src/vendor/uploads/v1/manifest.txt, at
// x/y/uploads/V/files/src/vendor/uploads/v1/manifest.txt, so the upload root
// …/files/src/vendor/uploads/v1/ held an object named "manifest.…", which
// made it another upload's: the file, and every other object there, was
// LeftoverHeld, which a resume's sweep and reconcile leave unbooked. Only an
// object with a manifest object's name makes a root another upload's now,
// so they are LeftoverNested, kept and booked. A root that holds one of the
// upload's manifest objects, whatever else it holds, is still another
// upload's.
func TestCleanedLeftoverOf_AFileNamedLikeAManifestIsNoManifest(t *testing.T) {
	root := CleanedFilesRoot("x//y", "V")
	require.Equal(t, "x/y/uploads/V/files/", root)
	const dir = "src/vendor/uploads/v1/"
	named, beside := root+dir+"manifest.txt", root+dir+"lib.go"
	for _, tc := range []struct {
		name   string
		key    string
		stored []string // besides the key
		want   LeftoverFate
	}{
		{name: "the file named manifest.txt", key: named, want: LeftoverNested},
		{name: "a file beside it", key: beside, stored: []string{named}, want: LeftoverNested},
		{name: "files named like a manifest that none is", key: beside, stored: []string{
			root + dir + "manifest.yaml", root + dir + "manifest.webmanifest", root + dir + "manifest.", root + dir + "manifest.d/a.json",
		}, want: LeftoverNested},
		{name: "a manifest beside the file", key: named, stored: []string{root + dir + ManifestFileNameGZ}, want: LeftoverHeld},
		{name: "a manifest in the upload's root", key: named, stored: []string{"x/y/uploads/V/" + PartialManifestFileNameGZ},
			want: LeftoverHeld},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := &leftoverLister{keys: append([]string{tc.key}, tc.stored...)}
			got, err := CleanedLeftoverOf(context.Background(), NewStoredUploads(l, "b"), root, tc.key)
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
	for _, name := range manifestObjectNames2169 {
		t.Run("a root that holds "+name, func(t *testing.T) {
			l := &leftoverLister{keys: []string{named, root + dir + name}}
			got, err := CleanedLeftoverOf(context.Background(), NewStoredUploads(l, "b"), root, named)
			require.NoError(t, err)
			assert.Equal(t, LeftoverHeld, got, "a real manifest's root is another upload's")
		})
	}
}

// TestStoredUploads_HoldingTakesOnlyAManifestObject pins #2169 for every
// caller of Holding: delete, prune, lifecycle and balance ask it of a prior
// key, and a resume's sweep and reconcile of what a stopped run left. A root
// holds a manifest when an object directly in it has the name of one of an
// upload's manifest objects, at the current root and the pre-#1012 one, and
// not for any other object named "manifest.…".
func TestStoredUploads_HoldingTakesOnlyAManifestObject(t *testing.T) {
	for _, name := range manifestObjectNames2169 {
		for _, root := range []string{"p/uploads/u/", "p//uploads/u/"} {
			s := NewStoredUploads(listedKeys{keys: []string{root + name}}, "b")
			got, err := s.Holding(context.Background(), "p/uploads/u/shard-0/chunk-0.tar.zst")
			require.NoError(t, err)
			assert.Equal(t, root, got, "%s in %s", name, root)
		}
	}
	for _, name := range []string{"manifest.txt", "manifest.yaml", "manifest.xml", "manifest.webmanifest", "manifest.jsonl",
		"manifest.", "manifest.d/manifest.json.gz", "manifest.json.gz/"} {
		s := NewStoredUploads(listedKeys{keys: []string{"p/uploads/u/" + name}}, "b")
		got, err := s.Holding(context.Background(), "p/uploads/u/shard-0/chunk-0.tar.zst")
		require.NoError(t, err)
		assert.Empty(t, got, name)
	}
}

// TestIsManifestObjectName pins the names Holding takes for a manifest
// object's (#2169): each a release has stored one at, and any other with a
// "json" part a later release might, but no other "manifest.…" name.
func TestIsManifestObjectName(t *testing.T) {
	for _, name := range append(slices.Clone(manifestObjectNames2169), "manifest.v3.json.gz", "manifest.json.bak") {
		assert.True(t, IsManifestObjectName(name), name)
		assert.True(t, strings.HasPrefix(name, manifestNamePrefix), name)
	}
	for _, name := range []string{"manifest.txt", "manifest.yaml", "manifest.webmanifest", "manifest.jsonl", "manifest.json5",
		"manifest.", "manifest", "manifest.d/manifest.json", "manifest.json.gz/", "a/manifest.json.gz", "Manifest.json",
		"my-manifest.json", ""} {
		assert.False(t, IsManifestObjectName(name), name)
	}
}

// pagedLister lists keys a page of one at a time, with each page's last key
// as the token to the next, as S3 pages a listing. broken, when set, is how
// a truncated page goes wrong: "no-token", with no token, or "same-token",
// with the one it was asked with.
type pagedLister struct {
	keys     []string
	broken   string
	requests int
}

func (l *pagedLister) ListObjectsV2(_ context.Context, in *s3.ListObjectsV2Input, _ ...func(*s3.Options)) (*s3.ListObjectsV2Output, error) {
	l.requests++
	var keys []string
	for _, k := range l.keys {
		if strings.HasPrefix(k, aws.ToString(in.Prefix)) && k > aws.ToString(in.ContinuationToken) {
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)
	out := &s3.ListObjectsV2Output{}
	if len(keys) > 1 {
		keys = keys[:1]
		out.IsTruncated, out.NextContinuationToken = aws.Bool(true), aws.String(keys[0])
		switch {
		case l.broken == "no-token":
			out.NextContinuationToken = nil
		case l.broken == "same-token" && in.ContinuationToken != nil:
			out.NextContinuationToken, keys = in.ContinuationToken, nil
		}
	}
	for _, k := range keys {
		out.Contents = append(out.Contents, types.Object{Key: aws.String(k)})
	}
	return out, nil
}

// TestStoredUploads_ListsPastWhatIsNoManifest pins #2169's listing of a
// root: names that aren't a manifest object's, such as manifest.a.txt, can
// sort before a manifest's, so it reads on, page by page, to find one. A
// listing whose pages S3 doesn't give the next of is an error, as any other
// failed LIST is, not a root that holds none, and isn't kept.
func TestStoredUploads_ListsPastWhatIsNoManifest(t *testing.T) {
	const root = "p/uploads/u/"
	keys := []string{root + "manifest.a.txt", root + "manifest.b.txt", root + ManifestFileNameGZ, root + "manifest.txt"}
	l := &pagedLister{keys: keys}
	got, err := NewStoredUploads(l, "b").Holding(context.Background(), root+"shard-0/chunk-0.tar.zst")
	require.NoError(t, err)
	assert.Equal(t, root, got)
	assert.Equal(t, 3, l.requests, "it stops at the manifest")

	l = &pagedLister{keys: []string{root + "manifest.a.txt", root + "manifest.txt"}}
	got, err = NewStoredUploads(l, "b").Holding(context.Background(), root+"shard-0/chunk-0.tar.zst")
	require.NoError(t, err)
	assert.Empty(t, got, "no manifest object in the root, nor in its pre-#1012 twin")

	for _, broken := range []string{"no-token", "same-token"} {
		t.Run(broken, func(t *testing.T) {
			l := &pagedLister{keys: []string{root + "manifest.a.txt", root + "manifest.b.txt", root + "manifest.c.txt",
				root + ManifestFileNameGZ}, broken: broken}
			s := NewStoredUploads(l, "b")
			_, err := s.Holding(context.Background(), root+"shard-0/chunk-0.tar.zst")
			require.Error(t, err)
			assert.Contains(t, err.Error(), "list s3://b/"+root+"manifest.: S3 said more objects follow")
			before := l.requests
			l.broken = ""
			got, err := s.Holding(context.Background(), root+"shard-0/chunk-0.tar.zst")
			require.NoError(t, err)
			assert.Equal(t, root, got, "the failed listing isn't kept")
			assert.Greater(t, l.requests, before)
		})
	}
}
