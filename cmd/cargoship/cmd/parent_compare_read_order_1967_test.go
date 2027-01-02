package cmd

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestCompare_AFinalManifestEarlierInTheReadOrder pins #1967. The check at
// the write compared only the keys the snapshot held, so a final manifest
// stored since at a key a read tries first, as one under an encrypted name
// beside the plaintext one judged, wasn't seen, though a reader resolves the
// version by it now. One at a key a read tries after the snapshot's, or any
// other object, changes nothing a reader resolves.
func TestCompare_AFinalManifestEarlierInTheReadOrder(t *testing.T) {
	const prefix, id = "p1967", "20261207-1967"
	at := func(name string) string { return manifest.UploadsPrefix(prefix) + id + "/" + name }
	chunk := manifest.UploadsPrefix(prefix) + id + "/shard-1/chunk-1.tar.zst"
	for _, tc := range []struct {
		name     string
		snapshot []string // besides chunk
		added    string
		refused  bool
	}{
		{"a compressed manifest beside the uncompressed one judged", []string{at(manifest.ManifestFileName)},
			at(manifest.ManifestFileNameGZ), true},
		{"an encrypted manifest beside the plaintext one judged", []string{at(manifest.ManifestFileNameGZ)},
			at(manifest.EncryptedManifestFileNameGZ), true},
		{"an uncompressed encrypted manifest beside the plaintext one judged", []string{at(manifest.ManifestFileNameGZ)},
			at(manifest.EncryptedManifestFileName), true},
		{"an uncompressed manifest beside the compressed one judged", []string{at(manifest.ManifestFileNameGZ)},
			at(manifest.ManifestFileName), false},
		{"a plaintext manifest beside the encrypted one judged", []string{at(manifest.EncryptedManifestFileNameGZ)},
			at(manifest.ManifestFileNameGZ), false},
		{"a partial manifest", []string{at(manifest.ManifestFileNameGZ)},
			at(manifest.PartialManifestFileNameGZ), false},
		{"another data object", []string{at(manifest.ManifestFileNameGZ)},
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

// TestDropStoredSinceTheRead pins which final manifests the snapshot taken
// after a read leaves out (#1971 review): those at a key a read tries before
// the one read that the listing before the read didn't hold as they are now.
func TestDropStoredSinceTheRead(t *testing.T) {
	const prefix, id = "p1971", "20261207-1971"
	order := manifest.ManifestReadOrder(prefix, id)
	enc, plain := order[0], manifest.UploadsPrefix(prefix)+id+"/"+manifest.ManifestFileNameGZ
	after := manifest.UploadsPrefix(prefix) + id + "/" + manifest.ManifestFileName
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
			map[string]string{plain: `"p"`, after: `"l"`}, plain, map[string]string{plain: `"p"`, after: `"l"`}},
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
