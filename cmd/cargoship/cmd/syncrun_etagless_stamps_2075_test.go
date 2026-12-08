package cmd

import (
	"context"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestSyncParent_RewrittenSinceListing pins what a HEAD after the snapshot's
// listing takes for a rewrite of a manifest the listing gave no ETag for
// (#2079 review L1): another size, or a time last modified more than a
// second after the one listed. A HEAD's time to the second, of a listing's to
// the millisecond, rounded either way, isn't one.
func TestSyncParent_RewrittenSinceListing(t *testing.T) {
	const k = "p/uploads/u/manifest.json.gz"
	listed := time.Date(2026, 12, 8, 10, 0, 0, 499e6, time.UTC)
	p := &syncParent{bucket: "b", objects: map[string]string{k: ""}, sizes: map[string]int64{k: 100},
		modified: map[string]time.Time{k: listed}}
	for _, tc := range []struct {
		name     string
		size     *int64
		modified *time.Time
		want     string // a fragment of the rewrite it shows, or "" for none
	}{
		{"the size and time listed", aws.Int64(100), aws.Time(listed), ""},
		{"another size", aws.Int64(101), aws.Time(listed), "found 101 bytes, not the 100 listed"},
		{"the time to the second, truncated", aws.Int64(100), aws.Time(listed.Truncate(time.Second)), ""},
		{"the time to the second, rounded up", aws.Int64(100), aws.Time(listed.Add(time.Second).Truncate(time.Second)), ""},
		{"a second later", aws.Int64(100), aws.Time(listed.Add(time.Second)), ""},
		{"two seconds later", aws.Int64(100), aws.Time(listed.Add(2 * time.Second)), "last modified at"},
		{"neither given", nil, nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := p.rewrittenSinceListing(k, &s3.HeadObjectOutput{ContentLength: tc.size, LastModified: tc.modified})
			if tc.want == "" {
				assert.Empty(t, got)
				return
			}
			assert.Contains(t, got, tc.want)
		})
	}
}

// TestExpiredListing_UnrecordedOnAStoreWhoseListingsGiveNoETags pins how an
// expiry holds a version's manifest to the stamp the entry records of it
// (#2075): by the listing's ETag, or a HEAD's after it, and by size. A ""
// ETag is no ETag, in the listing or in the stamp: a manifest of the size
// stamped with no ETag to compare can't be told from the one stamped.
func TestExpiredListing_UnrecordedOnAStoreWhoseListingsGiveNoETags(t *testing.T) {
	const id, k = "v", "p/uploads/v/manifest.json.gz"
	stamp := func(etag string, size int64) manifest.ObjectStamp {
		return manifest.ObjectStamp{Key: k, Size: size, ETag: etag}
	}
	for _, tc := range []struct {
		name          string
		stamp, listed manifest.ObjectStamp
		head          string // the ETag a HEAD after the listing gave of it
		want          string // "", "replaced" or "untold"
	}{
		{"the listing gives the stamp's ETag", stamp(`"e"`, 10), stamp(`"e"`, 10), "", ""},
		{"the listing gives another", stamp(`"e"`, 10), stamp(`"f"`, 10), "", "replaced"},
		{"a HEAD gives the stamp's", stamp(`"e"`, 10), stamp("", 10), `"e"`, ""},
		{"a HEAD gives another", stamp(`"e"`, 10), stamp("", 10), `"f"`, "replaced"},
		{"no ETag, another size", stamp(`"e"`, 10), stamp("", 11), "", "replaced"},
		{"no ETag, the stamp's size", stamp(`"e"`, 10), stamp("", 10), "", "untold"},
		{"a stamp with no ETag, a HEAD's", stamp("", 10), stamp("", 10), `"e"`, "untold"},
		{"a stamp with no ETag, no ETag listed, its size", stamp("", 10), stamp("", 10), "", "untold"},
		{"a stamp with no ETag, another size", stamp("", 10), stamp("", 11), "", "replaced"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := &expiredListing{manifests: map[string]bool{id: true},
				objects: map[string]manifest.ObjectStamp{k: tc.listed}, finals: map[string][]string{id: {k}}}
			if tc.head != "" {
				l.heads = map[string]string{k: tc.head}
			}
			replaced, unstamped, untold := l.unrecorded([]string{id}, map[string]manifest.ObjectStamp{id: tc.stamp}, nil)
			assert.Empty(t, unstamped)
			got := ""
			switch {
			case len(replaced) > 0:
				got = "replaced"
			case len(untold) > 0:
				got = "untold"
			}
			assert.Equal(t, tc.want, got)
		})
	}
}

// TestExpiredListing_RewrittenByCompactionIsToldFromTheStamp pins #2075 in
// rewrittenByCompaction: a manifest listed with no ETag, of the size
// stamped, beside a backup of another size, isn't taken for a compaction of
// the stamped one, as a "" stamp of a compaction a refresh recorded took a
// manifest of its size written over it for one.
func TestExpiredListing_RewrittenByCompactionIsToldFromTheStamp(t *testing.T) {
	const id, k = "v", "p/uploads/v/manifest.json.gz"
	bak := manifest.ObjectStamp{Key: k + preCompactBackupSuffix, Size: 10}
	for _, tc := range []struct {
		name  string
		stamp manifest.ObjectStamp
		cur   manifest.ObjectStamp
		head  string
		want  bool
	}{
		{"the manifest before it stamped, the compaction listed with no ETag",
			manifest.ObjectStamp{Key: k, Size: 10, ETag: `"e"`}, manifest.ObjectStamp{Key: k, Size: 12}, "", true},
		{"the compaction stamped with no ETag, one of its size listed with none",
			manifest.ObjectStamp{Key: k, Size: 12}, manifest.ObjectStamp{Key: k, Size: 12}, "", false},
		{"the manifest before it stamped, a HEAD gives its ETag",
			manifest.ObjectStamp{Key: k, Size: 10, ETag: `"e"`}, manifest.ObjectStamp{Key: k, Size: 12}, `"e"`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := &expiredListing{objects: map[string]manifest.ObjectStamp{k: tc.cur, bak.Key: bak}}
			if tc.head != "" {
				l.heads = map[string]string{k: tc.head}
			}
			assert.Equal(t, tc.want, l.rewrittenByCompaction(id, map[string]manifest.ObjectStamp{id: tc.stamp}))
		})
	}
}

// TestExpiredListing_HeadStamped pins the HEADs an expiry makes on a store
// whose listings give no ETags (#2075): one of each version's stamped
// manifest, or its first final one where it has no stamp, listed with no
// ETag, once; none of a manifest listed with one, or of a version with no
// manifest listed. The refresh records a HEAD's ETag (stamps), and none
// where the HEAD was denied.
func TestExpiredListing_HeadStamped(t *testing.T) {
	const prefix = "p"
	key := func(id string) string { return manifest.UploadsPrefix(prefix) + id + "/" + manifest.ManifestFileNameGZ }
	l := &expiredListing{manifests: map[string]bool{"a": true, "b": true, "c": true},
		objects: map[string]manifest.ObjectStamp{key("a"): {Key: key("a"), Size: 1}, key("b"): {Key: key("b"), Size: 2,
			ETag: `"b"`}, key("c"): {Key: key("c"), Size: 3}},
		finals: map[string][]string{"a": {key("a")}, "b": {key("b")}, "c": {key("c")}}}
	stamps := map[string]manifest.ObjectStamp{"a": {Key: key("a"), Size: 1, ETag: `"a"`}, "b": {Key: key("b"), Size: 2}}
	heads, requests := 0, 0
	client := countingHeads2070{objectLister2012{objects: l.objects, requests: &requests,
		heads: map[string]string{key("a"): `"a"`, key("c"): `"c"`}}, &heads}
	for range 2 {
		require.NoError(t, l.headStamped(context.Background(), client, "b", []string{"a", "b", "c", "d"}, stamps))
	}
	assert.Equal(t, 2, heads, "a's stamped manifest and c's first, once each")
	assert.Equal(t, map[string]string{key("a"): `"a"`, key("c"): `"c"`}, l.heads)
	got := l.stamps([]string{"a", "b", "c"}, stamps)
	assert.Equal(t, `"a"`, got["a"].ETag, "the HEAD's ETag")
	assert.Equal(t, `"b"`, got["b"].ETag, "the listing's")
	assert.Equal(t, `"c"`, got["c"].ETag, "the HEAD's, of a version with no stamp")

	denied := &expiredListing{objects: map[string]manifest.ObjectStamp{key("a"): {Key: key("a"), Size: 1}},
		finals: map[string][]string{"a": {key("a")}}}
	client.objectLister2012.heads = nil // S3 denies the HEADs
	require.NoError(t, denied.headStamped(context.Background(), client, "b", []string{"a"}, stamps))
	assert.Contains(t, denied.headless[key("a")], "a HEAD of it was denied")
	assert.Empty(t, denied.stamps([]string{"a"}, stamps)["a"].ETag, "no ETag to record")
}

// TestSyncParent_TheWriteHoldsAnUnlistedManifest pins what the check at the
// write holds of a snapshot's manifest its listing gave no ETag for (#2075,
// #2073 review I5): a read's ETag (unlisted), or else a HEAD's (heads), which
// headUnlisted compares a HEAD with; and of one no HEAD gave one of
// (headless), its size, which sizeHeadless compares the write's listing
// with.
func TestSyncParent_TheWriteHoldsAnUnlistedManifest(t *testing.T) {
	p := &syncParent{unlisted: map[string]string{"a": `"read"`}, heads: map[string]string{"a": `"headed"`, "b": `"b"`}}
	assert.Equal(t, map[string]string{"a": `"read"`, "b": `"b"`}, p.heldUnlisted())
	assert.Equal(t, map[string]string{"b": `"b"`}, (&syncParent{heads: map[string]string{"b": `"b"`}}).heldUnlisted())
	assert.Empty(t, (&syncParent{}).heldUnlisted())

	root := manifest.UploadsPrefix("p") + "u/"
	m, n, o := root+manifest.ManifestFileNameGZ, root+manifest.ManifestFileName, root+"chunk-0.tar"
	p = &syncParent{prefix: "p", uploadID: "u", objects: map[string]string{m: "", n: "", o: ""},
		sizes:    map[string]int64{m: 10, n: 10, o: 10},
		headless: map[string]string{m: "a HEAD of it was denied", n: "a HEAD of it was denied"}}
	now := map[string]string{m: "", n: "", o: ""}
	assert.Nil(t, p.compare(now))
	p.sizeHeadless(now, map[string]int64{m: 11, n: 10, o: 11})
	assert.NotEmpty(t, now[m], "another size is a rewrite")
	assert.Empty(t, now[n], "the same size can't be told")
	assert.Empty(t, now[o], "only a manifest no HEAD gave an ETag of is compared by size")
	changed := p.compare(now)
	require.NotNil(t, changed, "compare sees the manifest rewritten")
	assert.Contains(t, changed.what, "was rewritten")
}
