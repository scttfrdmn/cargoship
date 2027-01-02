package manifest

import (
	"context"
	"fmt"
	"path"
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
// compaction's backup. #2433 review, N3: it is the names of the keys
// ManifestObjectKeys and PartialManifestObjectKeys give, so a name a later
// release adds there is checked too.
var manifestObjectNames2169 = manifestObjectNamesOf()

// manifestObjectNamesOf is manifestObjectNames2169.
func manifestObjectNamesOf() []string {
	names := []string{ManifestFileNameGZ + CompactionBackupSuffix}
	for _, k := range slices.Concat(ManifestObjectKeys("p", "u"), PartialManifestObjectKeys("p", "u")) {
		names = append(names, path.Base(k))
	}
	slices.Sort(names)
	return slices.Compact(names)
}

// TestManifestObjectNames2169 pins the list the #2169 tests check: the
// seven names a release has stored a manifest object at.
func TestManifestObjectNames2169(t *testing.T) {
	assert.ElementsMatch(t, []string{ManifestFileNameGZ, ManifestFileName, EncryptedManifestFileNameGZ,
		EncryptedManifestFileName, PartialManifestFileNameGZ, PartialEncryptedManifestFileNameGZ,
		ManifestFileNameGZ + CompactionBackupSuffix}, manifestObjectNames2169)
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
// upload's manifest objects, and not for any other object named
// "manifest.…". #3167: the root before #1012 is no longer asked of.
func TestStoredUploads_HoldingTakesOnlyAManifestObject(t *testing.T) {
	for _, name := range manifestObjectNames2169 {
		const root = "p/uploads/u/"
		s := NewStoredUploads(listedKeys{keys: []string{root + name}}, "b")
		got, err := s.Holding(context.Background(), "p/uploads/u/shard-0/chunk-0.tar.zst")
		require.NoError(t, err)
		assert.Equal(t, root, got, "%s in %s", name, root)
		s = NewStoredUploads(listedKeys{keys: []string{"p//uploads/u/" + name}}, "b")
		got, err = s.Holding(context.Background(), "p/uploads/u/shard-0/chunk-0.tar.zst")
		require.NoError(t, err)
		assert.Empty(t, got, "%s in the root before #1012, which isn't asked of (#3167)", name)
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
// as the token to the next, as S3 pages a listing. With a delimiter, the
// keys below one past the prefix are one entry, a common prefix, as S3
// rolls them up. broken, when set, is how a truncated page goes wrong:
// "no-token", with no token, "same-token", with the one it was asked with,
// or "no-truncated", with a token but no IsTruncated (#2433 review, N1).
type pagedLister struct {
	keys       []string
	broken     string
	requests   int
	delimiters []string // each request's
}

func (l *pagedLister) ListObjectsV2(_ context.Context, in *s3.ListObjectsV2Input, _ ...func(*s3.Options)) (*s3.ListObjectsV2Output, error) {
	l.requests++
	l.delimiters = append(l.delimiters, aws.ToString(in.Delimiter))
	prefix, delim := aws.ToString(in.Prefix), aws.ToString(in.Delimiter)
	var entries []string
	rolled := map[string]bool{}
	for _, k := range l.keys {
		rest, ok := strings.CutPrefix(k, prefix)
		if !ok {
			continue
		}
		if i := strings.Index(rest, delim); delim != "" && i >= 0 {
			k = prefix + rest[:i+len(delim)]
			rolled[k] = true
		}
		if k > aws.ToString(in.ContinuationToken) && !slices.Contains(entries, k) {
			entries = append(entries, k)
		}
	}
	slices.Sort(entries)
	out := &s3.ListObjectsV2Output{IsTruncated: aws.Bool(false)}
	if len(entries) > 1 {
		entries = entries[:1]
		out.IsTruncated, out.NextContinuationToken = aws.Bool(true), aws.String(entries[0])
		switch {
		case l.broken == "no-token":
			out.NextContinuationToken = nil
		case l.broken == "same-token" && in.ContinuationToken != nil:
			out.NextContinuationToken, entries = in.ContinuationToken, nil
		case l.broken == "no-truncated":
			out.IsTruncated = nil
		}
	}
	for _, k := range entries {
		if rolled[k] {
			out.CommonPrefixes = append(out.CommonPrefixes, types.CommonPrefix{Prefix: aws.String(k)})
			continue
		}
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
	assert.Empty(t, got, "no manifest object in the root")

	// #2433 review, N1: a page with a token that says nothing of more
	// following, from a store that breaks S3's contract, is read as more
	// following, not as the last page.
	t.Run("no-truncated", func(t *testing.T) {
		l := &pagedLister{keys: []string{root + "manifest.a.txt", root + "manifest.b.txt", root + ManifestFileNameGZ},
			broken: "no-truncated"}
		got, err := NewStoredUploads(l, "b").Holding(context.Background(), root+"shard-0/chunk-0.tar.zst")
		require.NoError(t, err)
		assert.Equal(t, root, got, "it reads on to the manifest")
	})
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

// TestStoredUploads_AskedWithADelimiter pins the delimiter Holding lists a
// root with (#2433 review, N2): the objects below a directory of the root
// named manifest.d/ are one entry, not a page each, so a root with many
// there is read in a page or two, and none of them is taken for an object
// directly in the root.
func TestStoredUploads_AskedWithADelimiter(t *testing.T) {
	const root = "p/uploads/u/"
	var keys []string
	for i := range 100 {
		keys = append(keys, fmt.Sprintf("%smanifest.d/%03d/%s", root, i, ManifestFileNameGZ))
	}
	l := &pagedLister{keys: keys}
	got, err := NewStoredUploads(l, "b").Holding(context.Background(), root+"shard-0/chunk-0.tar.zst")
	require.NoError(t, err)
	assert.Empty(t, got, "no manifest object directly in the root")
	assert.Equal(t, 1, l.requests, "a page for the root's manifest.d/")
	assert.Equal(t, slices.Repeat([]string{"/"}, l.requests), l.delimiters, "each request's delimiter")

	l = &pagedLister{keys: append(keys, root+ManifestFileNameGZ)}
	got, err = NewStoredUploads(l, "b").Holding(context.Background(), root+"shard-0/chunk-0.tar.zst")
	require.NoError(t, err)
	assert.Equal(t, root, got)
	assert.Equal(t, 2, l.requests, "manifest.d/, then the manifest")
}
