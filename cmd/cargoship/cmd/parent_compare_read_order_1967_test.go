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
