package manifest

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestManifestStorageGuard_CheckChainTrustsNoDataForAKey pins the #2363
// review's first finding, and round 2's. A writer's check accepted an
// encrypted version when nothing but its envelope showed the key it is
// sealed under, and then (round 1) when its data did. But anyone who may seal
// a manifest under a key may store data under it too, so a planted version
// that named data stored under its own key passed (shape A), and a version
// sealed under the writer's key vouched for the one it builds on (shape B):
// the writer built on chains every read refuses. A writer now builds only on
// versions sealed under its own key or a key TrustKeys names, whatever their
// data, and trusting its own key gets nothing past it.
func TestManifestStorageGuard_CheckChainTrustsNoDataForAKey(t *testing.T) {
	k1, k2 := sealedK1, sealedK2
	at, data := sealedAt, sealedData
	sses3 := ObjectEncryption{Algorithm: "AES256"}
	old := kmsManifestsSince.Add(-30 * 24 * time.Hour)
	w1 := []string{k1.KMSKeyID}

	tests := []struct {
		name       string
		chain      []chainVersion
		writerKeys []string
		trustKeys  []string
		wantRefus  string // the version refused, "" for none
		wantNote   string // a note the check makes, refused or not
		wantHeads  int
		// readerRefuses is whether CheckHead, a read's check, refuses the
		// chain as it stands.
		readerRefuses bool
	}{
		{name: "an encrypted version naming no data over data outside KMS",
			chain: []chainVersion{{id: "v2", encrypted: true, manifest: at(k2)},
				{id: "v1", manifest: at(sses3), data: data(sses3)}},
			writerKeys: w1, wantRefus: "v2", wantHeads: 1}, // v1's data, a plaintext version's
		{name: "the same, sealed under the writer's key",
			chain: []chainVersion{{id: "v2", encrypted: true, manifest: at(k2)},
				{id: "v1", manifest: at(sses3), data: data(sses3)}},
			writerKeys: []string{k2.KMSKeyID}, wantHeads: 1},
		{name: "the same, its key trusted",
			chain: []chainVersion{{id: "v2", encrypted: true, manifest: at(k2)},
				{id: "v1", manifest: at(sses3), data: data(sses3)}},
			writerKeys: w1, trustKeys: []string{k2.KMSKeyID}, wantNote: "trusted on request", wantHeads: 1},
		{name: "an encrypted version over an old plaintext one with data under another key",
			chain: []chainVersion{{id: "v2", encrypted: true, manifest: at(k2)},
				{id: "v1", manifest: storedObject{k1, old}, data: &storedObject{k1, old}}},
			writerKeys: w1, wantRefus: "v2", wantHeads: -1},
		// Shape A: data stored under the key it is sealed under shows nothing
		// its envelope doesn't. A read accepts the HEAD, but the version the
		// writer would seal over it is one every read refuses.
		{name: "shape A: the first encrypted version, over data outside KMS, naming data under its key",
			chain: []chainVersion{{id: "v2", encrypted: true, manifest: at(k2), data: data(k2)},
				{id: "v1", manifest: at(sses3), data: data(sses3)}},
			writerKeys: w1, wantRefus: "v2", wantHeads: 1},
		{name: "the same, the writer's own key trusted",
			chain: []chainVersion{{id: "v2", encrypted: true, manifest: at(k2), data: data(k2)},
				{id: "v1", manifest: at(sses3), data: data(sses3)}},
			writerKeys: w1, trustKeys: w1, wantRefus: "v2", wantHeads: 1},
		// Shape B: a version under the writer's key vouches for nothing below.
		{name: "shape B: a bottom version resealed under another key, naming its data under it, under the writer's HEAD",
			chain: []chainVersion{{id: "v2", encrypted: true, manifest: at(k1), data: data(k1)},
				{id: "v1", encrypted: true, manifest: at(k2), data: data(k2)}},
			writerKeys: w1, wantRefus: "v1", readerRefuses: true},
		{name: "the same, the writer's own key trusted",
			chain: []chainVersion{{id: "v2", encrypted: true, manifest: at(k1), data: data(k1)},
				{id: "v1", encrypted: true, manifest: at(k2), data: data(k2)}},
			writerKeys: w1, trustKeys: w1, wantRefus: "v1", readerRefuses: true},
		{name: "a bottom version resealed under another key, naming no data, under the writer's HEAD",
			chain: []chainVersion{{id: "v2", encrypted: true, manifest: at(k1), data: data(k1)},
				{id: "v1", encrypted: true, manifest: at(k2)}},
			writerKeys: w1, wantRefus: "v1", readerRefuses: true},
		// A move to a new key: the versions under the old key are built on
		// with that key trusted, on each run.
		{name: "a move to a new key: the versions under the old key",
			chain: []chainVersion{{id: "v3", encrypted: true, manifest: at(k2), data: data(k2)},
				{id: "v2", encrypted: true, manifest: at(k1)},
				{id: "v1", encrypted: true, manifest: at(k1), data: data(k1)}},
			writerKeys: []string{k2.KMSKeyID}, wantRefus: "v2", readerRefuses: true},
		{name: "the same, the old key trusted",
			chain: []chainVersion{{id: "v3", encrypted: true, manifest: at(k2), data: data(k2)},
				{id: "v2", encrypted: true, manifest: at(k1)},
				{id: "v1", encrypted: true, manifest: at(k1), data: data(k1)}},
			writerKeys: []string{k2.KMSKeyID}, trustKeys: w1, wantNote: "2 versions this writer builds on, the newest upload v2",
			readerRefuses: true},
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
				assert.NotContains(t, err.Error(), "--trust-manifest-key "+tc.writerKeys[0])
			}
			if tc.wantNote == "" {
				assert.Empty(t, g.Notes())
			} else {
				require.Len(t, g.Notes(), 1, "one note, not one for each version it turned into one")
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
