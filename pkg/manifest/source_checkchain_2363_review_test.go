package manifest

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestManifestStorageGuard_CheckChainRefusesAnEncryptedVersionNothingKeys pins
// the #2363 review's first finding. A writer's check accepted an encrypted
// version when nothing but its envelope showed the key it is sealed under:
// one that names no data, or whose only evidence is data outside KMS, or data
// noted for its age. A read accepts such a HEAD too, but the writer then
// sealed the next version under its own key over it, which every read
// refuses, and every later run built on that. And a version sealed under the
// writer's key vouched for the one below it, so a bottom version resealed
// under another key, naming no data, under the writer's HEAD passed with no
// request, while a read (CheckHead) refuses the chain.
func TestManifestStorageGuard_CheckChainRefusesAnEncryptedVersionNothingKeys(t *testing.T) {
	k1, k2 := sealedK1, sealedK2
	at, data := sealedAt, sealedData
	sses3 := ObjectEncryption{Algorithm: "AES256"}
	old := kmsManifestsSince.Add(-30 * 24 * time.Hour)

	tests := []struct {
		name       string
		chain      []chainVersion
		writerKeys []string
		trustKeys  []string
		wantRefus  string // the version refused, "" for none
		wantNote   string // a note the check makes, refused or not
		wantHeads  int    // -1: don't check
		// readerRefuses is whether CheckHead, a read's check, refuses the
		// chain as it stands.
		readerRefuses bool
	}{
		{name: "an encrypted version naming no data over data outside KMS",
			chain: []chainVersion{{id: "v2", encrypted: true, manifest: at(k2)},
				{id: "v1", manifest: at(sses3), data: data(sses3)}},
			writerKeys: []string{k1.KMSKeyID}, wantRefus: "v2", wantHeads: -1},
		{name: "the same, sealed under the writer's key",
			chain: []chainVersion{{id: "v2", encrypted: true, manifest: at(k2)},
				{id: "v1", manifest: at(sses3), data: data(sses3)}},
			writerKeys: []string{k2.KMSKeyID}, wantHeads: 1}, // v1's data, a plaintext version's
		{name: "the same, its key trusted",
			chain: []chainVersion{{id: "v2", encrypted: true, manifest: at(k2)},
				{id: "v1", manifest: at(sses3), data: data(sses3)}},
			writerKeys: []string{k1.KMSKeyID}, trustKeys: []string{k2.KMSKeyID}, wantNote: "trusted on request",
			wantHeads: -1},
		{name: "an encrypted version over an old plaintext one with data under another key",
			chain: []chainVersion{{id: "v2", encrypted: true, manifest: at(k2)},
				{id: "v1", manifest: storedObject{k1, old}, data: &storedObject{k1, old}}},
			writerKeys: []string{k1.KMSKeyID}, wantRefus: "v2", wantNote: "before v0.44.0", wantHeads: -1},
		{name: "a bottom version resealed under another key, naming no data, under the writer's HEAD",
			chain: []chainVersion{{id: "v2", encrypted: true, manifest: at(k1), data: data(k1)},
				{id: "v1", encrypted: true, manifest: at(k2)}},
			writerKeys: []string{k1.KMSKeyID}, wantRefus: "v1", wantHeads: 0, readerRefuses: true},
		{name: "a bottom version resealed under another key, naming its data, under the writer's HEAD",
			chain: []chainVersion{{id: "v2", encrypted: true, manifest: at(k1), data: data(k1)},
				{id: "v1", encrypted: true, manifest: at(k2), data: data(k1)}},
			writerKeys: []string{k1.KMSKeyID}, wantRefus: "v1", wantHeads: -1, readerRefuses: true},
		// A key rotation leaves the versions under the old key their links
		// and their data, which tie their key.
		{name: "a rotation: the versions under the old key are tied by their links and data",
			chain: []chainVersion{{id: "v3", encrypted: true, manifest: at(k2), data: data(k2)},
				{id: "v2", encrypted: true, manifest: at(k1)},
				{id: "v1", encrypted: true, manifest: at(k1), data: data(k1)}},
			writerKeys: []string{k2.KMSKeyID}, wantHeads: 1, readerRefuses: true},
		{name: "the first encrypted version, over data outside KMS, naming data under its key",
			chain: []chainVersion{{id: "v2", encrypted: true, manifest: at(k2), data: data(k2)},
				{id: "v1", manifest: at(sses3), data: data(sses3)}},
			writerKeys: []string{k1.KMSKeyID}, wantHeads: -1},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f, chain := buildChain(tc.chain)
			g := NewManifestStorageGuard(f, "b", "p", tc.chain[0].id).Chain(chain).TrustKeys(tc.trustKeys).
				WriterKeys(tc.writerKeys)
			err := g.CheckChain(context.Background())
			if tc.wantRefus == "" {
				require.NoError(t, err)
			} else {
				var ke *ManifestKeyError
				require.ErrorAs(t, err, &ke)
				assert.Equal(t, tc.wantRefus, ke.UploadID)
				assert.ErrorIs(t, err, ErrManifestKeyNotTrusted)
				assert.Contains(t, err.Error(), "--trust-manifest-key "+ke.Key)
			}
			if tc.wantNote == "" {
				assert.Empty(t, g.Notes())
			} else {
				require.Len(t, g.Notes(), 1, "one note, not one for each refusal it turned into one")
				assert.Contains(t, g.Notes()[0], tc.wantNote)
			}
			if tc.wantHeads >= 0 {
				assert.Equal(t, tc.wantHeads, f.heads)
			}

			// What a read's check of the chain refuses, for the record.
			rf, rchain := buildChain(tc.chain)
			rerr := NewManifestStorageGuard(rf, "b", "p", tc.chain[0].id).Chain(rchain).CheckHead(context.Background())
			assert.Equal(t, tc.readerRefuses, rerr != nil, "CheckHead: %v", rerr)
		})
	}
}
