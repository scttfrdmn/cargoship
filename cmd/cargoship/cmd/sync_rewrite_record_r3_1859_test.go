package cmd

import (
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/manifestcache"
)

const r3ID = "20261207-0000000000001859"

// r3Keys are the keys under r3ID's root the tests below list.
var r3Keys = struct{ root, mf, enc, bak, chunk string }{
	root:  "p/uploads/" + r3ID + "/",
	mf:    "p/uploads/" + r3ID + "/" + manifest.ManifestFileNameGZ,
	enc:   "p/uploads/" + r3ID + "/" + manifest.EncryptedManifestFileNameGZ,
	bak:   "p/uploads/" + r3ID + "/" + manifest.ManifestFileNameGZ + preCompactBackupSuffix,
	chunk: "p/uploads/" + r3ID + "/shard-1/chunk-rebalance-2.tar.zst",
}

// TestNewRewrite pins what a record of a version found rewritten lists
// (#1751, #1859, #2005 review F2): its data objects, its newest S3 time, and
// its final manifests with their sizes, none when it wasn't listed with
// them.
func TestNewRewrite(t *testing.T) {
	k := r3Keys
	at := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	v := &syncParent{prefix: "p", uploadID: r3ID,
		objects:  map[string]string{k.mf: `"m"`, k.bak: `"b"`, k.chunk: `"c"`},
		modified: map[string]time.Time{k.mf: at, k.bak: at.Add(-time.Minute), k.chunk: at.Add(time.Second)},
		sizes:    map[string]int64{k.mf: 100, k.bak: 90, k.chunk: 5}}
	r := newRewrite(v)
	assert.Equal(t, r3ID, r.UploadID)
	assert.Equal(t, []string{k.chunk}, r.Objects, "data objects only")
	assert.Equal(t, at.Add(time.Second), r.Listed)
	assert.Equal(t, map[string]string{k.mf: `"m"`}, r.Manifests)
	assert.Equal(t, map[string]int64{k.mf: 100}, r.ManifestSizes)
	assert.WithinDuration(t, time.Now(), r.At, time.Minute)

	v.sizes = nil
	assert.Nil(t, newRewrite(v).ManifestSizes, "listed without sizes")
}

// TestSyncParent_FinalManifestSizes pins the sizes a record lists of a
// version's final manifests (#2005 review F2).
func TestSyncParent_FinalManifestSizes(t *testing.T) {
	k := r3Keys
	v := &syncParent{prefix: "p", uploadID: r3ID, objects: map[string]string{k.mf: `"m"`, k.enc: `"e"`, k.chunk: `"c"`},
		sizes: map[string]int64{k.mf: 100, k.enc: 120, k.chunk: 5}}
	assert.Equal(t, map[string]int64{k.mf: 100, k.enc: 120}, v.finalManifestSizes())
	v.objects = map[string]string{k.chunk: `"c"`}
	assert.Nil(t, v.finalManifestSizes(), "no final manifest")
	v.sizes = nil
	assert.Nil(t, v.finalManifestSizes(), "listed without sizes")
}

// TestSyncParent_UnrecordedManifest pins which final manifest a record
// doesn't list (#1859): the first, in the order a read tries them, whose key
// or ETag isn't one recorded, quotes aside. #2070: or that can't be told
// from the one recorded, for want of an ETag, listed or a HEAD's.
func TestSyncParent_UnrecordedManifest(t *testing.T) {
	k := r3Keys
	sized := map[string]int64{k.mf: 100}
	for _, tc := range []struct {
		name     string
		objects  map[string]string
		heads    map[string]string // a HEAD's ETags of those listed with none
		recorded map[string]string
		recSizes map[string]int64 // the sizes recorded; the ones listed are sized's
		want     string
	}{
		{"the one recorded", map[string]string{k.mf: `"m"`}, nil, map[string]string{k.mf: `"m"`}, nil, ""},
		{"the one recorded, unquoted", map[string]string{k.mf: "m"}, nil, map[string]string{k.mf: `"m"`}, nil, ""},
		{"another ETag", map[string]string{k.mf: `"n"`}, nil, map[string]string{k.mf: `"m"`}, nil, k.mf},
		{"another key", map[string]string{k.mf: `"m"`, k.enc: `"e"`}, nil, map[string]string{k.mf: `"m"`}, nil, k.enc},
		{"none stored", map[string]string{k.chunk: `"c"`}, nil, map[string]string{k.mf: `"m"`}, nil, ""},
		{"none recorded", map[string]string{k.mf: `"m"`}, nil, nil, nil, k.mf},
		{"no ETag listed or recorded, of the size recorded", map[string]string{k.mf: ""}, nil,
			map[string]string{k.mf: ""}, sized, k.mf},
		{"no ETag listed or recorded, of another size", map[string]string{k.mf: ""}, nil,
			map[string]string{k.mf: ""}, map[string]int64{k.mf: 99}, k.mf},
		{"no ETag listed or recorded, no size recorded", map[string]string{k.mf: ""}, nil,
			map[string]string{k.mf: ""}, nil, k.mf},
		{"no ETag listed, a HEAD's the one recorded", map[string]string{k.mf: ""}, map[string]string{k.mf: `"m"`},
			map[string]string{k.mf: "m"}, sized, ""},
		{"no ETag listed, a HEAD's another", map[string]string{k.mf: ""}, map[string]string{k.mf: `"n"`},
			map[string]string{k.mf: `"m"`}, sized, k.mf},
		{"no ETag recorded, a HEAD's listed", map[string]string{k.mf: ""}, map[string]string{k.mf: `"m"`},
			map[string]string{k.mf: ""}, sized, k.mf},
		{"no ETag recorded, the listing's", map[string]string{k.mf: `"m"`}, nil, map[string]string{k.mf: ""}, sized, k.mf},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := &syncParent{prefix: "p", uploadID: r3ID, objects: tc.objects, heads: tc.heads, sizes: sized}
			r := manifestcache.Rewrite{UploadID: r3ID, Manifests: tc.recorded, ManifestSizes: tc.recSizes}
			assert.Equal(t, tc.want, v.unrecordedManifest(r))
		})
	}
}

// TestMatchManifest pins how a manifest listed compares with the one a
// record lists (#2070): by ETag where both have one, quotes aside; by size
// where either has none and the sizes differ; and otherwise it can't be
// told from it. "" is no ETag, so two "" are never the same object.
func TestMatchManifest(t *testing.T) {
	for _, tc := range []struct {
		name     string
		etag     string
		size     int64
		sized    bool
		rec      string
		recSize  int64
		recSized bool
		want     manifestMatch
	}{
		{"the same ETag", `"m"`, 1, true, "m", 2, true, sameManifest},
		{"another ETag, of the same size", `"m"`, 1, true, `"n"`, 1, true, otherManifest},
		{"no ETags, of the same size", "", 1, true, "", 1, true, untoldManifest},
		{"no ETags, of another size", "", 1, true, "", 2, true, otherManifest},
		{"no ETags, no size recorded", "", 1, true, "", 0, false, untoldManifest},
		{"no ETags, not listed with a size", "", 0, false, "", 2, true, untoldManifest},
		{"none listed, one recorded, of the same size", "", 1, true, `"m"`, 1, true, untoldManifest},
		{"one listed, none recorded, of another size", `"m"`, 1, true, "", 2, true, otherManifest},
		{"quotes only", `""`, 1, true, `""`, 1, true, untoldManifest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, matchManifest(tc.etag, tc.size, tc.sized, tc.rec, tc.recSize, tc.recSized))
		})
	}
}

// TestSyncParent_CompactionOf pins how a cycle tells a compaction of a
// version it recorded from a manifest written over it (#2005 review F2): a
// manifest that isn't the one recorded, at a key the record lists, beside a
// backup of the size recorded, or of the ETag recorded when it records no
// size.
func TestSyncParent_CompactionOf(t *testing.T) {
	k := r3Keys
	sized := manifestcache.Rewrite{UploadID: r3ID, Manifests: map[string]string{k.mf: `"m1"`},
		ManifestSizes: map[string]int64{k.mf: 100}}
	unsized := manifestcache.Rewrite{UploadID: r3ID, Manifests: sized.Manifests}
	for _, tc := range []struct {
		name    string
		objects map[string]string
		sizes   map[string]int64
		r       manifestcache.Rewrite
		want    bool
	}{
		{"a backup of the size recorded", map[string]string{k.mf: `"m2"`, k.bak: `"x"`},
			map[string]int64{k.mf: 300, k.bak: 100}, sized, true},
		{"a backup of another size", map[string]string{k.mf: `"m2"`, k.bak: `"m1"`},
			map[string]int64{k.mf: 300, k.bak: 99}, sized, false},
		{"listed without sizes", map[string]string{k.mf: `"m2"`, k.bak: `"x"`}, nil, sized, false},
		{"no backup", map[string]string{k.mf: `"m2"`}, map[string]int64{k.mf: 300}, sized, false},
		{"the manifest recorded", map[string]string{k.mf: `"m1"`, k.bak: `"x"`},
			map[string]int64{k.mf: 100, k.bak: 100}, sized, false},
		{"a manifest at a key the record doesn't list", map[string]string{k.mf: `"m1"`, k.enc: `"e"`},
			map[string]int64{k.mf: 100, k.enc: 100}, sized, false},
		{"no size recorded, a backup of the ETag recorded", map[string]string{k.mf: `"m2"`, k.bak: "m1"},
			map[string]int64{k.mf: 300, k.bak: 7}, unsized, true},
		{"no size recorded, a backup of another ETag", map[string]string{k.mf: `"m2"`, k.bak: `"m0"`},
			map[string]int64{k.mf: 300, k.bak: 100}, unsized, false},
		// #2057: a copy of the backup, put back with a new ETag (SSE-KMS, a
		// multipart write), is no compaction.
		{"a manifest at the backup's size", map[string]string{k.mf: `"m2-1"`, k.bak: `"x"`},
			map[string]int64{k.mf: 100, k.bak: 100}, sized, false},
		{"no size recorded, a manifest at the backup's size", map[string]string{k.mf: `"m2-1"`, k.bak: `"m1"`},
			map[string]int64{k.mf: 7, k.bak: 7}, unsized, false},
		// #2070: "" is no ETag.
		{"no size recorded, no ETags", map[string]string{k.mf: "", k.bak: ""},
			map[string]int64{k.mf: 300, k.bak: 7}, manifestcache.Rewrite{UploadID: r3ID,
				Manifests: map[string]string{k.mf: ""}}, false},
		{"no ETags, a backup of the size recorded", map[string]string{k.mf: "", k.bak: ""},
			map[string]int64{k.mf: 300, k.bak: 100}, manifestcache.Rewrite{UploadID: r3ID,
				Manifests: map[string]string{k.mf: ""}, ManifestSizes: map[string]int64{k.mf: 100}}, true},
		{"no ETags, the manifest recorded's size", map[string]string{k.mf: "", k.bak: ""},
			map[string]int64{k.mf: 100, k.bak: 100}, manifestcache.Rewrite{UploadID: r3ID,
				Manifests: map[string]string{k.mf: ""}, ManifestSizes: map[string]int64{k.mf: 100}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := &syncParent{prefix: "p", uploadID: r3ID, objects: tc.objects, sizes: tc.sizes}
			assert.Equal(t, tc.want, v.compactionOf(tc.r))
		})
	}
}

// TestRecordedNamed pins the data objects a balance chunk isn't new among
// (#1859): those the entry names, and those each record lists.
func TestRecordedNamed(t *testing.T) {
	entry := &manifest.Manifest{UploadID: r3ID, Prefix: "p"}
	named := recordedNamed(entry, "p", map[string]manifestcache.Rewrite{
		"a": {UploadID: "a", Objects: []string{"p/uploads/a/shard-0/chunk-0.tar.zst"}},
		"b": {UploadID: "b", Objects: []string{"p/uploads/b/shard-1/chunk-rebalance-3.tar.zst"}},
	})
	assert.True(t, named["p/uploads/a/shard-0/chunk-0.tar.zst"])
	assert.True(t, named["p/uploads/b/shard-1/chunk-rebalance-3.tar.zst"])
	assert.False(t, named[r3Keys.chunk])
}

// TestReplacedRewrite_CauseAndWarning pins what a cycle says of a version
// whose manifest isn't one the record lists (#2005 review F1).
func TestReplacedRewrite_CauseAndWarning(t *testing.T) {
	at := time.Date(2026, 12, 7, 12, 0, 0, 0, time.FixedZone("PST", -8*3600))
	cause := replacedRewriteCause(manifestcache.Rewrite{UploadID: r3ID, At: at}, r3Keys.mf)
	assert.Contains(t, cause, "upload "+r3ID+", a version this writer found rewritten")
	assert.Contains(t, cause, "at 2026-12-07T20:00:00Z", "in UTC")
	assert.Contains(t, cause, "has a manifest that isn't one this writer recorded of it then: "+r3Keys.mf)
	w := replacedRewriteWarning(cause)
	assert.Contains(t, w, cause)
	assert.Contains(t, w, "uploads every file again as a full version")
	assert.Contains(t, w, "then the full version is a cost, not a loss")
}

// TestRecordFirstSight pins what an expiry records before it refreshes the
// entry (#2005 review F3, round 3): each version it found rewritten that no
// record lists, as listed, and the compaction it judged of one recorded,
// as listed; nothing else.
func TestRecordFirstSight(t *testing.T) {
	k := r3Keys
	const other = "20261207-0000000000000002"
	listedAs := func(etag string, size int64) *syncParent {
		return &syncParent{prefix: "p", uploadID: r3ID,
			objects: map[string]string{k.mf: etag, k.bak: `"b"`, k.chunk: `"c"`},
			sizes:   map[string]int64{k.mf: size, k.bak: 100, k.chunk: 5}}
	}
	recorded := manifestcache.Rewrite{UploadID: r3ID, At: time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC),
		Objects: []string{k.chunk}, Manifests: map[string]string{k.mf: `"m1"`}, ManifestSizes: map[string]int64{k.mf: 100}}
	entry := &manifest.Manifest{UploadID: r3ID, Prefix: "p"}
	for _, tc := range []struct {
		name      string
		before    []manifestcache.Rewrite
		found     []*syncParent
		compacted string
		want      map[string]string // the manifests r3ID's record lists after, nil for none
		compact   bool              // whether the record says they are a compaction's
		saved     bool
	}{
		{name: "nothing found"},
		{name: "a version no record lists: as listed", found: []*syncParent{listedAs(`"m2"`, 200)},
			want: map[string]string{k.mf: `"m2"`}, saved: true},
		{name: "a version recorded: left to the cycle's check", before: []manifestcache.Rewrite{recorded},
			found: []*syncParent{listedAs(`"m2"`, 200)}, want: recorded.Manifests},
		{name: "the compaction of a version recorded: as listed", before: []manifestcache.Rewrite{recorded},
			found: []*syncParent{listedAs(`"m3"`, 300)}, compacted: r3ID, want: map[string]string{k.mf: `"m3"`}, compact: true, saved: true},
		{name: "the compacted version, as recorded: left", before: []manifestcache.Rewrite{recorded},
			found: []*syncParent{listedAs(`"m1"`, 100)}, compacted: r3ID, want: recorded.Manifests},
		{name: "another version compacted: left", before: []manifestcache.Rewrite{recorded},
			found: []*syncParent{listedAs(`"m3"`, 300)}, compacted: other, want: recorded.Manifests},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, err := manifestcache.NewStore(t.TempDir())
			require.NoError(t, err)
			p := syncRunParams{manifestCache: store, bucket: "b", prefix: "p", sourcePath: "/src", writerID: "w1"}
			if len(tc.before) > 0 {
				require.NoError(t, store.SaveRewrites(cacheKeyFor(p), tc.before))
			}
			read := func() string {
				data, err := os.ReadFile(store.RewritesPath(cacheKeyFor(p)))
				if err != nil {
					return "none"
				}
				return string(data)
			}
			was := read()
			require.NoError(t, recordFirstSight(p, entry, tc.found, tc.compacted))
			rs, err := store.LoadRewrites(cacheKeyFor(p))
			require.NoError(t, err)
			var got map[string]string
			for _, r := range rs {
				if r.UploadID == r3ID {
					got = r.Manifests
					assert.Equal(t, tc.compact, r.Compacted)
					assert.Equal(t, []string{k.chunk}, r.Objects)
				}
			}
			assert.Equal(t, tc.want, got)
			if !tc.saved {
				assert.Equal(t, was, read(), "the record isn't written")
			}
		})
	}
	t.Run("a record that can't be read is left to the cycle's check", func(t *testing.T) {
		store, err := manifestcache.NewStore(t.TempDir())
		require.NoError(t, err)
		p := syncRunParams{manifestCache: store, bucket: "b", prefix: "p", sourcePath: "/src", writerID: "w1"}
		path := store.RewritesPath(cacheKeyFor(p))
		require.NoError(t, os.WriteFile(path, []byte("{not json"), 0o600))
		require.NoError(t, recordFirstSight(p, entry, []*syncParent{listedAs(`"m2"`, 200)}, ""))
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		assert.Equal(t, "{not json", string(data))
	})
	t.Run("no cache", func(t *testing.T) {
		assert.NoError(t, recordFirstSight(syncRunParams{}, entry, []*syncParent{listedAs(`"m2"`, 200)}, ""))
	})
}
