package cmd

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/scttfrdmn/cargoship/pkg/manifestcache"
)

// TestSyncParent_ManifestReplacedSince pins #1859's rule on the record of a
// version found rewritten: its manifest was written over since the record
// when a final manifest listed isn't one the record lists, by key and ETag,
// and no balance chunk named doesn't hold is listed at the record's time or
// after (#1847's rule: a tie is a balance since). A record that lists no
// manifest, as one written before v0.52.0 doesn't, judges nothing.
func TestSyncParent_ManifestReplacedSince(t *testing.T) {
	const id = "20261207-0000000000001859"
	own := "p/uploads/" + id + "/"
	mf, legacy := own+"manifest.json.gz", "p//uploads/"+id+"/manifest.json.gz"
	recordedChunk, newChunk := own+"shard-1/chunk-rebalance-2.tar.zst", own+"shard-1/chunk-rebalance-3.tar.zst"
	t0 := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	at := func(s int) time.Time { return t0.Add(time.Duration(s) * time.Second) }
	recorded := map[string]string{mf: `"m1"`}
	named := map[string]bool{recordedChunk: true}
	tests := []struct {
		name      string
		objects   map[string]string
		modified  map[string]time.Time
		manifests map[string]string // the record's; recorded when nil
		want      bool
	}{
		{name: "the manifest recorded", objects: map[string]string{mf: `"m1"`, recordedChunk: `"r"`},
			modified: map[string]time.Time{mf: at(10), recordedChunk: at(9)}},
		{name: "the manifest recorded, its ETag unquoted", objects: map[string]string{mf: "m1"},
			modified: map[string]time.Time{mf: at(10)}},
		{name: "another manifest, and no balance since", objects: map[string]string{mf: `"m2"`, recordedChunk: `"r"`},
			modified: map[string]time.Time{mf: at(20), recordedChunk: at(9)}, want: true},
		{name: "another manifest, and a recorded balance chunk in the record's second",
			objects:  map[string]string{mf: `"m2"`, recordedChunk: `"r"`},
			modified: map[string]time.Time{mf: at(20), recordedChunk: at(10)}, want: true},
		{name: "another manifest, and a balance since", objects: map[string]string{mf: `"m2"`, newChunk: `"n"`},
			modified: map[string]time.Time{mf: at(20), newChunk: at(19)}},
		{name: "another manifest, and a balance chunk in the record's second",
			objects:  map[string]string{mf: `"m2"`, newChunk: `"n"`},
			modified: map[string]time.Time{mf: at(20), newChunk: at(10)}},
		{name: "another manifest, and an unrecorded balance chunk from before the record",
			objects:  map[string]string{mf: `"m2"`, newChunk: `"n"`},
			modified: map[string]time.Time{mf: at(20), newChunk: at(9)}, want: true},
		{name: "a manifest at a key the record lists none at", objects: map[string]string{mf: `"m1"`, legacy: `"m1"`},
			modified: map[string]time.Time{mf: at(10), legacy: at(20)}, want: true},
		{name: "a recorded manifest gone, the other as recorded", objects: map[string]string{legacy: `"l"`},
			modified: map[string]time.Time{legacy: at(5)}, manifests: map[string]string{mf: `"m1"`, legacy: `"l"`}},
		{name: "a record that lists no manifest", objects: map[string]string{mf: `"m2"`},
			modified: map[string]time.Time{mf: at(20)}, manifests: map[string]string{}},
		// #2070: "" is no ETag, so a manifest listed with none can't be told
		// from one recorded with none, and is taken for written over.
		{name: "no ETag listed or recorded, and no balance since", objects: map[string]string{mf: ""},
			modified: map[string]time.Time{mf: at(10)}, manifests: map[string]string{mf: ""}, want: true},
		{name: "no ETag listed or recorded, and a balance since", objects: map[string]string{mf: "", newChunk: ""},
			modified: map[string]time.Time{mf: at(20), newChunk: at(19)}, manifests: map[string]string{mf: ""}},
		{name: "no ETag listed, and no balance since", objects: map[string]string{mf: ""},
			modified: map[string]time.Time{mf: at(10)}, want: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			manifests := tt.manifests
			if manifests == nil {
				manifests = recorded
			}
			v := &syncParent{bucket: "b", prefix: "p", uploadID: id, objects: tt.objects, modified: tt.modified}
			assert.Equal(t, tt.want, v.manifestReplacedSince(manifestcache.Rewrite{Listed: at(10), Manifests: manifests},
				named))
		})
	}
	v := &syncParent{bucket: "b", prefix: "p", uploadID: id, objects: map[string]string{mf: `"m1"`, legacy: `"l"`,
		own + "shard-0/chunk-0.tar.zst": `"c"`}}
	assert.Equal(t, map[string]string{mf: `"m1"`, legacy: `"l"`}, v.finalManifests(), "only final manifests")
	assert.Nil(t, (&syncParent{prefix: "p", uploadID: id}).finalManifests())
}
