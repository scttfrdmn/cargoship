package manifest

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestManifestStorageGuard_CheckChainJudgesAKeyBelowAPlaintextVersion pins
// the #2363 review's third round, first finding. A read judges an encrypted
// version over a plaintext one by the first KMS key the data at or below the
// plaintext version shows, but a writer's check judged only the keys of
// encrypted versions. So `sync --kms-key-id K2 --encrypt-manifest` over a
// plaintext dataset under K1 wrote a version every read refuses, and each
// sync after it built on that (the legitimate case). And a writer built on a
// plaintext bottom version rewritten with its data under another key (shape
// C), which the account's aws/s3 key does, for anyone who may write to the
// bucket. A writer now refuses the key below a plaintext version unless it
// is its own or a key TrustKeys names, as for an encrypted version's, and it
// judges the version it would write over a plaintext HEAD the same way.
func TestManifestStorageGuard_CheckChainJudgesAKeyBelowAPlaintextVersion(t *testing.T) {
	k1, k2 := sealedK1, sealedK2
	at, data := sealedAt, sealedData
	sses3 := ObjectEncryption{Algorithm: "AES256"}
	old := kmsManifestsSince.Add(-30 * 24 * time.Hour)
	w1, w2 := []string{k1.KMSKeyID}, []string{k2.KMSKeyID}

	tests := []struct {
		name       string
		chain      []chainVersion
		writerKeys []string
		trustKeys  []string
		wantRefus  string // the version whose data's key is refused, "" for none
		wantKey    string // the key refused
		wantNote   string // a note the check makes
		plain      bool   // the writer doesn't seal its version (no WriterSeals)
		// readerRefuses is whether CheckHead, a read's check, refuses the
		// chain as it stands.
		readerRefuses bool
	}{
		{name: "a move to the writer's key over a plaintext version whose data is under another",
			chain: []chainVersion{{id: "v2", encrypted: true, manifest: at(k2), data: data(k2)},
				{id: "v1", manifest: at(k1), data: data(k1)}},
			writerKeys: w2, wantRefus: "v1", wantKey: k1.KMSKeyID, readerRefuses: true},
		{name: "the same, the old key trusted",
			chain: []chainVersion{{id: "v2", encrypted: true, manifest: at(k2), data: data(k2)},
				{id: "v1", manifest: at(k1), data: data(k1)}},
			writerKeys: w2, trustKeys: w1, wantNote: "trusted on request (--trust-manifest-key " + k1.KMSKeyID + ")",
			readerRefuses: true},
		{name: "the same, the writer's own key trusted",
			chain: []chainVersion{{id: "v2", encrypted: true, manifest: at(k2), data: data(k2)},
				{id: "v1", manifest: at(k1), data: data(k1)}},
			writerKeys: w2, trustKeys: w2, wantRefus: "v1", wantKey: k1.KMSKeyID, readerRefuses: true},
		{name: "shape C: a plaintext bottom version rewritten under another key, below the writer's HEAD",
			chain: []chainVersion{{id: "v2", encrypted: true, manifest: at(k1), data: data(k1)},
				{id: "v1", manifest: at(k2), data: data(k2)}},
			writerKeys: w1, wantRefus: "v1", wantKey: k2.KMSKeyID, readerRefuses: true},
		{name: "a key shown further down, below a plaintext version that stored no data",
			chain: []chainVersion{{id: "v3", encrypted: true, manifest: at(k2), data: data(k2)},
				{id: "v2", manifest: at(k1)},
				{id: "v1", manifest: at(k1), data: data(k1)}},
			writerKeys: w2, wantRefus: "v1", wantKey: k1.KMSKeyID, readerRefuses: true},
		{name: "the walk stops at an encrypted version",
			chain: []chainVersion{{id: "v3", encrypted: true, manifest: at(k2), data: data(k2)},
				{id: "v2", manifest: at(k2), data: data(k2)},
				{id: "v1", encrypted: true, manifest: at(k2), data: data(k2)}},
			writerKeys: w2},
		{name: "data under the writer's key",
			chain: []chainVersion{{id: "v2", encrypted: true, manifest: at(k2), data: data(k2)},
				{id: "v1", manifest: at(k2), data: data(k2)}},
			writerKeys: w2},
		{name: "data outside KMS shows no key",
			chain: []chainVersion{{id: "v2", encrypted: true, manifest: at(k2), data: data(k2)},
				{id: "v1", manifest: at(sses3), data: data(sses3)}},
			writerKeys: w2},
		{name: "data under another key stored before v0.44.0 shows no key",
			chain: []chainVersion{{id: "v2", encrypted: true, manifest: at(k2), data: data(k2)},
				{id: "v1", manifest: storedObject{k1, old}, data: &storedObject{k1, old}}},
			writerKeys: w2, wantNote: "before v0.44.0"},
		// The version the writer would write over a plaintext HEAD is judged
		// as a read of it would judge it.
		{name: "the version the writer would write over a plaintext HEAD whose data is under another key",
			chain:      []chainVersion{{id: "v1", manifest: at(k1), data: data(k1)}},
			writerKeys: w2, wantRefus: "v1", wantKey: k1.KMSKeyID},
		{name: "the same, the old key trusted",
			chain:      []chainVersion{{id: "v1", manifest: at(k1), data: data(k1)}},
			writerKeys: w2, trustKeys: w1, wantNote: "trusted on request (--trust-manifest-key " + k1.KMSKeyID + ")",
		},
		{name: "the same, by a writer whose manifests are plaintext",
			chain:      []chainVersion{{id: "v1", manifest: at(k1), data: data(k1)}},
			writerKeys: w2, plain: true},
		{name: "a plaintext HEAD whose data is under the writer's key",
			chain:      []chainVersion{{id: "v1", manifest: at(k2), data: data(k2)}},
			writerKeys: w2},
		{name: "a plaintext HEAD whose data is outside KMS",
			chain:      []chainVersion{{id: "v1", manifest: at(sses3), data: data(sses3)}},
			writerKeys: w2},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f, chain := buildChain(tc.chain)
			g := NewManifestStorageGuard(f, "b", "p", tc.chain[0].id).Chain(chain).TrustKeys(tc.trustKeys).
				WriterKeys(tc.writerKeys).WriterSeals(!tc.plain)
			err := g.CheckChain(context.Background())
			if tc.wantRefus == "" {
				require.NoError(t, err)
			} else {
				var ke *ManifestKeyError
				require.ErrorAs(t, err, &ke)
				assert.Equal(t, tc.wantRefus, ke.DataUploadID)
				assert.Equal(t, tc.wantKey, ke.Key)
				assert.ErrorIs(t, err, ErrManifestKeyNotTrusted)
				assert.Contains(t, err.Error(), "the data of upload "+tc.wantRefus)
				assert.Contains(t, err.Error(), "is stored under KMS key "+tc.wantKey)
				assert.Contains(t, err.Error(), "--trust-manifest-key "+tc.wantKey)
				assert.NotContains(t, err.Error(), "--trust-manifest-key "+tc.writerKeys[0])
			}
			if tc.wantNote == "" {
				assert.Empty(t, g.Notes())
			} else {
				require.Len(t, g.Notes(), 1)
				assert.Contains(t, g.Notes()[0], tc.wantNote)
			}
			// No request beyond those of the plaintext versions' own checks,
			// which a check given no writer key makes.
			nf, nchain := buildChain(tc.chain)
			_ = NewManifestStorageGuard(nf, "b", "p", tc.chain[0].id).Chain(nchain).TrustKeys(tc.trustKeys).
				CheckChain(context.Background())
			assert.Equal(t, nf.heads, f.heads, "HEAD requests")

			rf, rchain := buildChain(tc.chain)
			rerr := NewManifestStorageGuard(rf, "b", "p", tc.chain[0].id).Chain(rchain).CheckHead(context.Background())
			assert.Equal(t, tc.readerRefuses, rerr != nil, "CheckHead: %v", rerr)
		})
	}
}
