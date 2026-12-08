package cmd

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestCompare_AFinalManifestEarlierInTheReadOrder pins #1967. The check at
// the write compared only the keys the snapshot held, so a final manifest
// stored since at a key a read tries first, as one at the current key beside
// the legacy one judged, after a RemoveLegacyManifests that failed, or under
// an encrypted name beside the plaintext one judged, wasn't seen, though a
// reader resolves the version by it now. One at a key a read tries after the
// snapshot's, or any other object, changes nothing a reader resolves.
func TestCompare_AFinalManifestEarlierInTheReadOrder(t *testing.T) {
	const prefix, id = "p1967", "20261207-1967"
	at := func(base int, name string) string { return manifest.UploadsPrefixes(prefix)[base] + id + "/" + name }
	const current, legacy = 0, 1
	chunk := manifest.UploadsPrefix(prefix) + id + "/shard-1/chunk-1.tar.zst"
	for _, tc := range []struct {
		name     string
		snapshot []string // besides chunk
		added    string
		refused  bool
	}{
		{"a current-key manifest beside the legacy one judged", []string{at(legacy, manifest.ManifestFileNameGZ)},
			at(current, manifest.ManifestFileNameGZ), true},
		{"a current-key manifest, uncompressed, beside the legacy one judged", []string{at(legacy, manifest.ManifestFileNameGZ)},
			at(current, manifest.ManifestFileName), true},
		{"a compressed manifest beside the uncompressed one judged", []string{at(current, manifest.ManifestFileName)},
			at(current, manifest.ManifestFileNameGZ), true},
		{"an encrypted manifest beside the plaintext one judged", []string{at(current, manifest.ManifestFileNameGZ)},
			at(current, manifest.EncryptedManifestFileNameGZ), true},
		{"a legacy encrypted manifest beside the plaintext one judged", []string{at(current, manifest.ManifestFileNameGZ)},
			at(legacy, manifest.EncryptedManifestFileName), true},
		{"a legacy manifest beside the current one judged", []string{at(current, manifest.ManifestFileNameGZ)},
			at(legacy, manifest.ManifestFileNameGZ), false},
		{"a plaintext manifest beside the encrypted one judged", []string{at(current, manifest.EncryptedManifestFileNameGZ)},
			at(current, manifest.ManifestFileNameGZ), false},
		{"a partial manifest", []string{at(current, manifest.ManifestFileNameGZ)},
			at(current, manifest.PartialManifestFileNameGZ), false},
		{"another data object", []string{at(current, manifest.ManifestFileNameGZ)},
			manifest.UploadsPrefix(prefix) + id + "/shard-2/chunk-2.tar.zst", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			snap := map[string]string{chunk: `"c"`}
			for _, k := range tc.snapshot {
				snap[k] = `"m"`
			}
			now := map[string]string{tc.added: `"new"`}
			for k, v := range snap {
				now[k] = v
			}
			p := &syncParent{bucket: "b", prefix: prefix, uploadID: id, objects: snap}
			changed := p.compare(now)
			if !tc.refused {
				assert.Nil(t, changed, "nothing a reader resolves changed")
				return
			}
			require.NotNil(t, changed, "a reader now resolves the version by %s", tc.added)
			assert.Equal(t, "was rewritten (as a dataset prune compacts a version)", changed.what)
		})
	}
}

// TestCompare_ALegacyManifestSupersededAtTheCurrentKey pins #1971's review
// nit: a balance or a prune of a version judged at its legacy key writes
// the current key and removes the legacy one, so the check at the write saw
// one object gone and said the version "lost 1 of its 2 objects (a delete
// removes them before the manifest)". Only its manifest moved: it was
// rewritten. A data object gone too is still refused, and said as gone
// beside the rewrite, not counting the manifest the rewrite removed (#1976
// review round 3).
func TestCompare_ALegacyManifestSupersededAtTheCurrentKey(t *testing.T) {
	const prefix, id = "p1971", "20261207-1971"
	legacy := manifest.UploadsPrefixes(prefix)[1] + id + "/" + manifest.ManifestFileNameGZ
	current := manifest.UploadsPrefix(prefix) + id + "/" + manifest.ManifestFileNameGZ
	chunk1 := manifest.UploadsPrefix(prefix) + id + "/shard-1/chunk-1.tar.zst"
	chunk2 := manifest.UploadsPrefix(prefix) + id + "/shard-2/chunk-2.tar.zst"
	p := &syncParent{bucket: "b", prefix: prefix, uploadID: id,
		objects: map[string]string{legacy: `"m"`, chunk1: `"c1"`, chunk2: `"c2"`}}

	changed := p.compare(map[string]string{current: `"m2"`, chunk1: `"c1"`, chunk2: `"c2"`})
	require.NotNil(t, changed)
	assert.Equal(t, "was rewritten (as a dataset prune compacts a version)", changed.what)

	changed = p.compare(map[string]string{current: `"m2"`, chunk1: `"c1"`})
	require.NotNil(t, changed)
	assert.Equal(t, "was rewritten (its manifest replaced, as a `cargoship balance --execute` or a dataset prune "+
		"replaces it), and 1 of its 3 objects is gone", changed.what)
}

// TestDropStoredSinceTheRead pins which final manifests the snapshot taken
// after a read leaves out (#1971 review): those at a key a read tries before
// the one read that the listing before the read didn't hold as they are now.
func TestDropStoredSinceTheRead(t *testing.T) {
	const prefix, id = "p1971", "20261207-1971"
	order := manifest.ManifestReadOrder(prefix, id)
	enc, plain := order[0], manifest.UploadsPrefix(prefix)+id+"/"+manifest.ManifestFileNameGZ
	legacy := manifest.UploadsPrefixes(prefix)[1] + id + "/" + manifest.ManifestFileNameGZ
	chunk := manifest.UploadsPrefix(prefix) + id + "/shard-1/chunk-1.tar.zst"
	for _, tc := range []struct {
		name       string
		first, now map[string]string
		read       string
		want       map[string]string
	}{
		{"stored since the read, before the key read", map[string]string{plain: `"p"`},
			map[string]string{enc: `"e"`, plain: `"p"`, chunk: `"c"`}, plain, map[string]string{plain: `"p"`, chunk: `"c"`}},
		{"held by the first listing, unchanged", map[string]string{enc: `"e"`, plain: `"p"`},
			map[string]string{enc: `"e"`, plain: `"p"`}, plain, map[string]string{enc: `"e"`, plain: `"p"`}},
		{"held by the first listing, changed since", map[string]string{enc: `"e"`, plain: `"p"`},
			map[string]string{enc: `"e2"`, plain: `"p"`}, plain, map[string]string{plain: `"p"`}},
		{"after the key read", map[string]string{plain: `"p"`},
			map[string]string{plain: `"p"`, legacy: `"l"`}, plain, map[string]string{plain: `"p"`, legacy: `"l"`}},
		{"a key read that isn't a final manifest's", map[string]string{},
			map[string]string{enc: `"e"`, chunk: `"c"`}, chunk, map[string]string{enc: `"e"`, chunk: `"c"`}},
		// #2014 review L1: a listing that gives no ETags lists a manifest
		// stored since with the "" a key the first listing didn't hold reads as.
		{"listed without an ETag, with no first listing", nil,
			map[string]string{enc: "", plain: `"p"`}, plain, map[string]string{plain: `"p"`}},
		{"listed without an ETag, not held by the first listing", map[string]string{plain: ""},
			map[string]string{enc: "", plain: ""}, plain, map[string]string{plain: ""}},
		{"listed without an ETag, held so by the first listing", map[string]string{enc: "", plain: ""},
			map[string]string{enc: "", plain: ""}, plain, map[string]string{enc: "", plain: ""}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dropStoredSinceTheRead(tc.now, tc.first, order, tc.read)
			assert.Equal(t, tc.want, tc.now)
		})
	}
}
