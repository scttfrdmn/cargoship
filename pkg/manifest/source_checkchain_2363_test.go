package manifest

import (
	"context"
	"testing"

	"github.com/aws/smithy-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestManifestStorageGuard_CheckChainJudgesEncryptedVersions pins #2363. The
// check a writer makes of the chain it builds on (sync, upload --incremental,
// a ghostship cycle) skipped encrypted versions, while #2300's readers judge
// each by the key it is sealed under. So a writer built every new version on
// a version planted under another key the writer may decrypt with, and each
// inherited its deletions, until a read refused the dataset. CheckChain now
// judges an encrypted version as a read does, before any of its data is read.
// A version sealed under a key the writer stores the dataset under
// (WriterKeys, its --kms-key-id) is accepted without a request: only someone
// who may use that key can seal one, and a sync after a key rotation builds
// on the version it sealed under the new key.
func TestManifestStorageGuard_CheckChainJudgesEncryptedVersions(t *testing.T) {
	k1, k2, k3 := sealedK1, sealedK2, sealedK3
	at, data := sealedAt, sealedData
	denied := &smithy.GenericAPIError{Code: "AccessDenied", Message: "Access Denied"}
	throttled := &smithy.GenericAPIError{Code: "SlowDown", Message: "Please reduce your request rate"}

	tests := []struct {
		name       string
		chain      []chainVersion
		headErr    map[string]error
		writerKeys []string
		trustKeys  []string
		wantRefus  string // the version refused, "" for none
		wantWant   string // the key it was judged against
		wantUnchkd bool   // ErrManifestUnchecked, not a refusal
		wantNote   string
		wantHeads  int // -1: don't check
	}{
		{name: "a chain sealed under one key takes no request",
			chain: []chainVersion{{id: "v2", encrypted: true, manifest: at(k1), data: data(k1)},
				{id: "v1", encrypted: true, manifest: at(k1), data: data(k1)}},
			wantHeads: 1},
		{name: "a version resealed under another key",
			chain: []chainVersion{{id: "v2", encrypted: true, manifest: at(k2), data: data(k1)},
				{id: "v1", encrypted: true, manifest: at(k1), data: data(k1)}},
			writerKeys: []string{k1.KMSKeyID}, wantRefus: "v2", wantWant: k1.KMSKeyID, wantHeads: -1},
		{name: "a version planted from metadata under another key",
			chain: []chainVersion{{id: "v2", encrypted: true, manifest: at(k2)},
				{id: "v1", encrypted: true, manifest: at(k1), data: data(k1)}},
			writerKeys: []string{k1.KMSKeyID}, wantRefus: "v2", wantWant: k1.KMSKeyID, wantHeads: -1},
		{name: "the same, its key trusted",
			chain: []chainVersion{{id: "v2", encrypted: true, manifest: at(k2)},
				{id: "v1", encrypted: true, manifest: at(k1), data: data(k1)}},
			trustKeys: []string{k2.KMSKeyID}, wantNote: "trusted on request", wantHeads: -1},
		{name: "a rotation: the sync after it writes under the new key",
			chain: []chainVersion{{id: "v2", encrypted: true, manifest: at(k2)},
				{id: "v1", encrypted: true, manifest: at(k1), data: data(k1)}},
			writerKeys: []string{k2.KMSKeyID}, wantHeads: -1},
		{name: "trusting another key",
			chain: []chainVersion{{id: "v2", encrypted: true, manifest: at(k2)},
				{id: "v1", encrypted: true, manifest: at(k1), data: data(k1)}},
			writerKeys: []string{k3.KMSKeyID}, trustKeys: []string{k3.KMSKeyID}, wantRefus: "v2", wantWant: k1.KMSKeyID,
			wantHeads: -1},
		{name: "an encrypted version over a plaintext one under another key",
			chain: []chainVersion{{id: "v2", encrypted: true, manifest: at(k2)},
				{id: "v1", manifest: at(k1), data: data(k1)}},
			wantRefus: "v2", wantWant: k1.KMSKeyID, wantHeads: -1},
		{name: "an encrypted version over a plaintext one under its key",
			chain: []chainVersion{{id: "v2", encrypted: true, manifest: at(k1), data: data(k1)},
				{id: "v1", manifest: at(k1), data: data(k1)}},
			wantHeads: -1},
		{name: "a single version sealed under the key of its data",
			chain:     []chainVersion{{id: "v1", encrypted: true, manifest: at(k1), data: data(k1)}},
			wantHeads: 1},
		{name: "a single version resealed under another key",
			chain:     []chainVersion{{id: "v1", encrypted: true, manifest: at(k2), data: data(k1)}},
			wantRefus: "v1", wantWant: k1.KMSKeyID, wantHeads: 1},
		// A writer S3 won't let HEAD the data (a write-only fleet writer)
		// sees no key it can tie the version's to, but its own.
		{name: "a single version whose data the writer may not HEAD",
			chain:     []chainVersion{{id: "v1", encrypted: true, manifest: at(k2), data: data(k1)}},
			headErr:   map[string]error{chunkOf("v1"): denied},
			wantRefus: "v1", wantHeads: -1},
		{name: "the same, sealed under the key the writer stores the dataset under",
			chain:      []chainVersion{{id: "v1", encrypted: true, manifest: at(k1), data: data(k1)}},
			headErr:    map[string]error{chunkOf("v1"): denied},
			writerKeys: []string{k1.KMSKeyID}, wantHeads: 0},
		// #2363 review: nothing ties v0's key to the dataset, and v1 is tied
		// only to v0's. It was accepted.
		{name: "the same, its data gone",
			chain:     []chainVersion{{id: "v1", encrypted: true, manifest: at(k2)}, {id: "v0", encrypted: true, manifest: at(k2)}},
			wantRefus: "v0", wantHeads: -1},
		{name: "a HEAD that fails is unchecked, not refused",
			chain:      []chainVersion{{id: "v1", encrypted: true, manifest: at(k1), data: data(k1)}},
			headErr:    map[string]error{chunkOf("v1"): throttled},
			wantUnchkd: true, wantHeads: -1},
		{name: "a version the read opened without learning its key",
			chain: []chainVersion{{id: "v2", encrypted: true, manifest: at(k1), unsealed: true},
				{id: "v1", encrypted: true, manifest: at(k1), data: data(k1)}},
			writerKeys: []string{k1.KMSKeyID}, wantRefus: "v2", wantHeads: -1},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f, chain := buildChain(tc.chain)
			f.headErr = tc.headErr
			g := NewManifestStorageGuard(f, "b", "p", tc.chain[0].id).Chain(chain).TrustKeys(tc.trustKeys).
				WriterKeys(tc.writerKeys)
			err := g.CheckChain(context.Background())
			switch {
			case tc.wantUnchkd:
				require.ErrorIs(t, err, ErrManifestUnchecked)
				assert.NotErrorIs(t, err, ErrManifestDowngrade)
			case tc.wantRefus != "":
				var ke *ManifestKeyError
				require.ErrorAs(t, err, &ke)
				assert.Equal(t, tc.wantRefus, ke.UploadID)
				assert.Equal(t, tc.wantWant, ke.Want)
				assert.ErrorIs(t, err, ErrManifestKeyNotTrusted)
				assert.ErrorIs(t, err, ErrManifestDowngrade)
			default:
				require.NoError(t, err)
				if tc.wantNote == "" {
					assert.Empty(t, g.Notes())
				} else {
					require.NotEmpty(t, g.Notes())
					assert.Contains(t, g.Notes()[0], tc.wantNote)
				}
			}
			if tc.wantHeads >= 0 {
				assert.Equal(t, tc.wantHeads, f.heads)
			}
		})
	}
}
