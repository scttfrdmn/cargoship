package cmd

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/manifestcache"
)

// TestRecordManifests pins which manifests a record of a version a cycle
// listed as rewritten lists (#2005 review F1, F2): those it was first made
// with, which a later record keeps; and when one listed now isn't among
// them, a compaction of the recorded one, a balance since, or a manifest
// written over them, which refuses the version.
func TestRecordManifests(t *testing.T) {
	const id = "20261207-0000000000002005"
	own := "p/uploads/" + id + "/"
	mf, bak := own+"manifest.json.gz", own+"manifest.json.gz"+preCompactBackupSuffix
	recordedChunk, newChunk := own+"shard-1/chunk-rebalance-2.tar.zst", own+"shard-1/chunk-rebalance-3.tar.zst"
	t0 := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	at := func(s int) time.Time { return t0.Add(time.Duration(s) * time.Second) }
	before := manifestcache.Rewrite{UploadID: id, Listed: at(10), Manifests: map[string]string{mf: `"m1"`},
		ManifestSizes: map[string]int64{mf: 100}}
	unsized := before
	unsized.ManifestSizes = nil
	etagless := before // #2070: made from a store's listing that gave no ETags
	etagless.Manifests = map[string]string{mf: ""}
	named := map[string]bool{recordedChunk: true}
	type want struct {
		manifests map[string]string
		sizes     map[string]int64
		compacted bool
		replaced  string
	}
	for _, tc := range []struct {
		name              string
		objects           map[string]string
		modified          map[string]time.Time
		sizes             map[string]int64
		before            manifestcache.Rewrite
		recorded, vouched bool
		want              want
	}{
		{name: "first recorded: as listed",
			objects: map[string]string{mf: `"m2"`}, sizes: map[string]int64{mf: 120},
			want: want{manifests: map[string]string{mf: `"m2"`}, sizes: map[string]int64{mf: 120}}},
		{name: "the manifest recorded: kept",
			objects: map[string]string{mf: `"m1"`, recordedChunk: `"r"`}, sizes: map[string]int64{mf: 100},
			modified: map[string]time.Time{mf: at(10), recordedChunk: at(9)}, before: before, recorded: true,
			want: want{manifests: before.Manifests, sizes: before.ManifestSizes}},
		{name: "another manifest, no balance since: replaced",
			objects: map[string]string{mf: `"m2"`, recordedChunk: `"r"`}, sizes: map[string]int64{mf: 100},
			modified: map[string]time.Time{mf: at(20), recordedChunk: at(9)}, before: before, recorded: true,
			want: want{replaced: mf}},
		{name: "another manifest, a balance since: the recorded ones are kept",
			objects: map[string]string{mf: `"m2"`, newChunk: `"n"`}, sizes: map[string]int64{mf: 130},
			modified: map[string]time.Time{mf: at(20), newChunk: at(19)}, before: before, recorded: true,
			want: want{manifests: before.Manifests, sizes: before.ManifestSizes}},
		// #2005 review round 3: the compaction is the new first sight.
		{name: "a compaction, its backup the size recorded: the compaction's are recorded",
			objects: map[string]string{mf: `"m3"`, bak: `"other-etag"`}, sizes: map[string]int64{mf: 300, bak: 100},
			modified: map[string]time.Time{mf: at(20), bak: at(20)}, before: before, recorded: true,
			want: want{manifests: map[string]string{mf: `"m3"`}, sizes: map[string]int64{mf: 300}, compacted: true}},
		{name: "a manifest over a recorded compaction, beside its backup: replaced",
			objects: map[string]string{mf: `"m1"`, bak: `"other-etag"`}, sizes: map[string]int64{mf: 100, bak: 100},
			modified: map[string]time.Time{mf: at(30), bak: at(20)}, recorded: true,
			before: manifestcache.Rewrite{UploadID: id, Listed: at(20), Manifests: map[string]string{mf: `"m3"`},
				ManifestSizes: map[string]int64{mf: 300}, Compacted: true},
			want: want{replaced: mf}},
		{name: "the recorded compaction: kept, compacted",
			objects: map[string]string{mf: `"m3"`, bak: `"other-etag"`}, sizes: map[string]int64{mf: 300, bak: 100},
			modified: map[string]time.Time{mf: at(20), bak: at(20)}, recorded: true,
			before: manifestcache.Rewrite{UploadID: id, Listed: at(20), Manifests: map[string]string{mf: `"m3"`},
				ManifestSizes: map[string]int64{mf: 300}, Compacted: true},
			want: want{manifests: map[string]string{mf: `"m3"`}, sizes: map[string]int64{mf: 300}, compacted: true}},
		{name: "a backup of another size: replaced",
			objects: map[string]string{mf: `"m3"`, bak: `"m1"`}, sizes: map[string]int64{mf: 300, bak: 99},
			modified: map[string]time.Time{mf: at(20), bak: at(20)}, before: before, recorded: true,
			want: want{replaced: mf}},
		{name: "a record with no sizes: a backup of the recorded ETag is a compaction, recorded",
			objects: map[string]string{mf: `"m3"`, bak: "m1"}, sizes: map[string]int64{mf: 300, bak: 7},
			modified: map[string]time.Time{mf: at(20), bak: at(20)}, before: unsized, recorded: true,
			want: want{manifests: map[string]string{mf: `"m3"`}, sizes: map[string]int64{mf: 300}, compacted: true}},
		{name: "a record with no sizes: a backup of another ETag isn't",
			objects: map[string]string{mf: `"m3"`, bak: `"m0"`}, sizes: map[string]int64{mf: 300, bak: 100},
			modified: map[string]time.Time{mf: at(20), bak: at(20)}, before: unsized, recorded: true,
			want: want{replaced: mf}},
		// #2070: "" is no ETag.
		{name: "no ETags, of the size recorded, no balance since: replaced",
			objects: map[string]string{mf: "", recordedChunk: ""}, sizes: map[string]int64{mf: 100},
			modified: map[string]time.Time{mf: at(10), recordedChunk: at(9)}, before: etagless, recorded: true,
			want: want{replaced: mf}},
		{name: "no ETags, of another size, no balance since: replaced",
			objects: map[string]string{mf: "", recordedChunk: ""}, sizes: map[string]int64{mf: 90},
			modified: map[string]time.Time{mf: at(20), recordedChunk: at(9)}, before: etagless, recorded: true,
			want: want{replaced: mf}},
		{name: "no ETag recorded, one listed of the size recorded: replaced",
			objects: map[string]string{mf: `"m1"`, recordedChunk: `"r"`}, sizes: map[string]int64{mf: 100},
			modified: map[string]time.Time{mf: at(10), recordedChunk: at(9)}, before: etagless, recorded: true,
			want: want{replaced: mf}},
		{name: "no ETags, a compaction, its backup the size recorded: the compaction's are recorded",
			objects: map[string]string{mf: "", bak: ""}, sizes: map[string]int64{mf: 300, bak: 100},
			modified: map[string]time.Time{mf: at(20), bak: at(20)}, before: etagless, recorded: true,
			want: want{manifests: map[string]string{mf: ""}, sizes: map[string]int64{mf: 300}, compacted: true}},
		{name: "a record with no manifests, from a cycle the expiry didn't vouch for: none",
			objects: map[string]string{mf: `"m2"`}, sizes: map[string]int64{mf: 120},
			before: manifestcache.Rewrite{UploadID: id}, recorded: true},
		{name: "a record with no manifests, from an expiry that vouched for it: as listed",
			objects: map[string]string{mf: `"m2"`}, sizes: map[string]int64{mf: 120},
			before: manifestcache.Rewrite{UploadID: id}, recorded: true, vouched: true,
			want: want{manifests: map[string]string{mf: `"m2"`}, sizes: map[string]int64{mf: 120}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := &syncParent{prefix: "p", uploadID: id, objects: tc.objects, modified: tc.modified, sizes: tc.sizes}
			var r manifestcache.Rewrite
			replaced := recordManifests(&r, v, tc.before, tc.recorded, tc.vouched, named)
			assert.Equal(t, tc.want, want{manifests: r.Manifests, sizes: r.ManifestSizes, compacted: r.Compacted,
				replaced: replaced})
		})
	}
}

// TestExpiredListing_CompactedRecorded pins how an expiry tells a compaction
// of a version the writer recorded rewritten (#2005 review F2): a manifest
// that isn't the one recorded, beside a backup of the size recorded.
func TestExpiredListing_CompactedRecorded(t *testing.T) {
	const id = "20261207-0000000000002005"
	mf := "p/uploads/" + id + "/" + manifest.ManifestFileNameGZ
	bak := mf + preCompactBackupSuffix
	r := manifestcache.Rewrite{UploadID: id, Manifests: map[string]string{mf: `"m1"`},
		ManifestSizes: map[string]int64{mf: 100}}
	unsized := manifestcache.Rewrite{UploadID: id, Manifests: r.Manifests}
	stamp := func(k, etag string, size int64) manifest.ObjectStamp {
		return manifest.ObjectStamp{Key: k, ETag: etag, Size: size}
	}
	for _, tc := range []struct {
		name    string
		objects map[string]manifest.ObjectStamp
		r       manifestcache.Rewrite
		want    bool
	}{
		{"a compaction", map[string]manifest.ObjectStamp{mf: stamp(mf, `"m2"`, 300), bak: stamp(bak, `"x"`, 100)}, r, true},
		{"the manifest recorded", map[string]manifest.ObjectStamp{mf: stamp(mf, "m1", 100), bak: stamp(bak, `"x"`, 100)}, r, false},
		{"no backup", map[string]manifest.ObjectStamp{mf: stamp(mf, `"m2"`, 300)}, r, false},
		{"a backup of another size", map[string]manifest.ObjectStamp{mf: stamp(mf, `"m2"`, 300), bak: stamp(bak, `"m1"`, 99)}, r, false},
		{"no record", map[string]manifest.ObjectStamp{mf: stamp(mf, `"m2"`, 300), bak: stamp(bak, `"x"`, 100)},
			manifestcache.Rewrite{}, false},
		{"a record with no sizes, a backup of its ETag",
			map[string]manifest.ObjectStamp{mf: stamp(mf, `"m2"`, 300), bak: stamp(bak, "m1", 7)}, unsized, true},
		{"a record with no sizes, a backup of another ETag",
			map[string]manifest.ObjectStamp{mf: stamp(mf, `"m2"`, 300), bak: stamp(bak, `"m0"`, 100)}, unsized, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := &expiredListing{objects: tc.objects, finals: map[string][]string{id: {mf}}}
			assert.Equal(t, tc.want, l.compactedRecorded(id, tc.r))
		})
	}
}
