package manifest

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestManifestStorageGuard_CheckChainRefusesSSEKMSDataThatShowsNoKey is the
// #2402 review's fifth round, nit 1. A read judges an encrypted version over
// a plaintext one by the first data under a KMS key at or below the
// plaintext version, and data stored with SSE-KMS whose HEAD names no key ID
// (a store that omits it, as for the AWS managed key) is a mismatch it
// refuses. A writer took that key, "", as data that shows no key, and built
// on it: below an encrypted version, and as the version it would seal over a
// plaintext HEAD, which every read then refuses. It now refuses it, and no
// key it trusts gets past it, as none names it. Data stored so before
// v0.44.0, with its version, is noted as before.
func TestManifestStorageGuard_CheckChainRefusesSSEKMSDataThatShowsNoKey(t *testing.T) {
	k1, k2 := sealedK1, sealedK2
	at, data := sealedAt, sealedData
	keyless := ObjectEncryption{Algorithm: "aws:kms"}
	old := kmsManifestsSince.Add(-30 * 24 * time.Hour)
	w1, w2 := []string{k1.KMSKeyID}, []string{k2.KMSKeyID}

	for _, tc := range []struct {
		name       string
		chain      []chainVersion
		writerKeys []string
		trustKeys  []string
		refused    bool
		note       string
	}{
		{name: "below a version sealed under the writer's key",
			chain: []chainVersion{{id: "v2", encrypted: true, manifest: at(k1), data: data(k1)},
				{id: "v1", manifest: at(k1), data: data(keyless)}},
			writerKeys: w1, refused: true},
		{name: "the same, with every key trusted",
			chain: []chainVersion{{id: "v2", encrypted: true, manifest: at(k1), data: data(k1)},
				{id: "v1", manifest: at(k1), data: data(keyless)}},
			writerKeys: w1, trustKeys: []string{k1.KMSKeyID, k2.KMSKeyID}, refused: true},
		{name: "the version the writer would seal over a plaintext HEAD",
			chain:      []chainVersion{{id: "v1", manifest: at(k2), data: data(keyless)}},
			writerKeys: w2, refused: true},
		{name: "stored so before v0.44.0, with its version",
			chain: []chainVersion{{id: "v2", encrypted: true, manifest: at(k1), data: data(k1)},
				{id: "v1", manifest: storedObject{k1, old}, data: &storedObject{keyless, old}}},
			writerKeys: w1, note: "before v0.44.0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, c := buildChain(tc.chain)
			g := NewManifestStorageGuard(f, "b", "p", tc.chain[0].id).Chain(c).TrustKeys(tc.trustKeys).
				WriterKeys(tc.writerKeys).WriterSeals(true)
			err := g.CheckChain(context.Background())
			if !tc.refused {
				require.NoError(t, err)
				// The plaintext version's own check notes it too, as a read's.
				assert.Contains(t, strings.Join(g.Notes(), "\n"), "with SSE-KMS under a key S3 doesn't name, not under "+
					tc.writerKeys[0]+". That data and upload v1's manifest were stored "+tc.note)
				return
			}
			require.Error(t, err, "a read refuses this chain, so a writer mustn't build on it")
			assert.ErrorIs(t, err, ErrManifestKeyNotTrusted)
			var ke *ManifestKeyError
			require.ErrorAs(t, err, &ke)
			assert.Equal(t, "v1", ke.DataUploadID)
			assert.Empty(t, ke.Key)
			msg := err.Error()
			for _, s := range []string{"the data of upload v1", "with SSE-KMS under a key S3 doesn't name",
				"no key can be trusted for it", "--sse-kms-key-id " + tc.writerKeys[0],
				"(sync --force, or an upload without --incremental)"} {
				assert.Contains(t, msg, s)
			}
			assert.NotContains(t, msg, "under KMS key ,")
			assert.NotContains(t, msg, "--trust-manifest-key  ")
			assert.Empty(t, g.Notes())
		})
	}

	// A read of the chain below the encrypted version refuses it too.
	f, c := buildChain([]chainVersion{{id: "v2", encrypted: true, manifest: at(k1), data: data(k1)},
		{id: "v1", manifest: at(k1), data: data(keyless)}})
	require.Error(t, NewManifestStorageGuard(f, "b", "p", "v2").Chain(c).CheckHead(context.Background()))
}

// TestManifestKeyError_AWriterNamesAFullVersionThatFitsEveryWriter is the
// round's nit 2. The aws/s3 advice named sync --force alone, in the refusal
// upload --incremental and resumes share, which a sync-only command doesn't
// fit.
func TestManifestKeyError_AWriterNamesAFullVersionThatFitsEveryWriter(t *testing.T) {
	f, c := buildChain([]chainVersion{{id: "v1", manifest: sealedAt(sealedK1), data: sealedData(sealedK1)}})
	err := NewManifestStorageGuard(f, "b", "p", "v1").Chain(c).WriterKeys([]string{sealedK2.KMSKeyID}).
		WriterSeals(true).CheckChain(context.Background())
	require.ErrorIs(t, err, ErrManifestKeyNotTrusted)
	assert.Contains(t, err.Error(), "which builds on none (sync --force, or an upload without --incremental)")
	assert.NotContains(t, err.Error(), "instead (sync --force)")
}
