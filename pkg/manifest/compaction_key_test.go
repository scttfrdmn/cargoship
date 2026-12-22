package manifest

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/aws/smithy-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestManifestStorageGuard_CompactionKey pins the key the #2638 review has
// prune store a compaction under: the key of the data a read of the
// compaction judges it by. That is its own data's, which vouches for the
// rest, when it names some under a KMS key; otherwise a read judges each
// object by it, so the chain's data must be under one key.
func TestManifestStorageGuard_CompactionKey(t *testing.T) {
	k1 := ObjectEncryption{Algorithm: "aws:kms", KMSKeyID: "arn:aws:kms:us-west-2:111122223333:key/one"}
	k2 := ObjectEncryption{Algorithm: "aws:kms", KMSKeyID: "arn:aws:kms:us-west-2:111122223333:key/two"}
	sses3 := ObjectEncryption{Algorithm: "AES256"}
	ka := ObjectEncryption{Algorithm: "aws:kms", KMSKeyID: "arn:aws:kms:us-west-2:444455556666:key/planter"}
	recent := kmsManifestsSince.Add(time.Hour)
	at := func(e ObjectEncryption) storedObject { return storedObject{e, recent} }
	data := func(e ObjectEncryption) *storedObject { o := at(e); return &o }
	// dated is stored as e, d after the others.
	dated := func(e ObjectEncryption, d time.Duration) storedObject { return storedObject{e, recent.Add(d)} }
	junk := func(d time.Duration) *storedObject { o := dated(ka, d); return &o }
	denied := &smithy.GenericAPIError{Code: "AccessDenied", Message: "Access Denied"}

	tests := []struct {
		name    string
		chain   []chainVersion
		headErr map[string]error
		named   []string // the versions whose data the compaction names; nil for each with data
		want    ObjectEncryption
		object  string
		keys    bool // ErrCompactionKeys
		over    bool // ErrDataStoredOver
		wantErr bool
	}{
		{name: "its own data's, which vouches for the older key's",
			chain: []chainVersion{{id: "v2", manifest: at(k2), data: data(k2), claim: k2.KMSKeyID},
				{id: "v1", manifest: at(k1), data: data(k1), claim: k1.KMSKeyID}},
			want: k2, object: chunkOf("v2")},
		{name: "the one key of a chain it names no data of its own in",
			chain: []chainVersion{{id: "v3", manifest: at(k2), claim: k2.KMSKeyID},
				{id: "v2", manifest: at(k1), data: data(k1), claim: k1.KMSKeyID},
				{id: "v1", manifest: at(k1), data: data(k1), claim: k1.KMSKeyID}},
			want: k1, object: chunkOf("v2")},
		{name: "refused, for two keys under one that names no data of its own",
			chain: []chainVersion{{id: "v3", manifest: at(k2), claim: k2.KMSKeyID},
				{id: "v2", manifest: at(k2), data: data(k2), claim: k2.KMSKeyID},
				{id: "v1", manifest: at(k1), data: data(k1), claim: k1.KMSKeyID}},
			keys: true},
		{name: "refused, for two keys under one whose own data is outside KMS",
			chain: []chainVersion{{id: "v3", manifest: at(sses3), data: data(sses3)},
				{id: "v2", manifest: at(k2), data: data(k2), claim: k2.KMSKeyID},
				{id: "v1", manifest: at(k1), data: data(k1), claim: k1.KMSKeyID}},
			keys: true},
		// The #2638 review, round 4, 1: a version's own samples can be data
		// a later version superseded, which the compaction doesn't name
		// and prune deletes. v2 stored every file again under K2.
		{name: "the key of what it names, not of data a later version superseded",
			chain: []chainVersion{{id: "v3", manifest: at(k2), claim: k2.KMSKeyID},
				{id: "v2", manifest: at(k2), data: data(k2), claim: k2.KMSKeyID},
				{id: "v1", manifest: at(k1), data: data(k1), claim: k1.KMSKeyID}},
			named: []string{"v2"}, want: k2, object: chunkOf("v2")},
		{name: "a HEAD S3 refused of data it doesn't name is no matter",
			chain: []chainVersion{{id: "v3", manifest: at(k2), claim: k2.KMSKeyID},
				{id: "v2", manifest: at(k2), data: data(k2), claim: k2.KMSKeyID},
				{id: "v1", manifest: at(k1), data: data(k1), claim: k1.KMSKeyID}},
			headErr: map[string]error{chunkOf("v1"): denied}, named: []string{"v2"}, want: k2, object: chunkOf("v2")},
		{name: "none, for data outside KMS",
			chain: []chainVersion{{id: "v2", manifest: at(sses3), data: data(sses3)},
				{id: "v1", manifest: at(sses3), data: data(sses3)}}},
		{name: "a sealed version's is its envelope's",
			chain: []chainVersion{{id: "v2", encrypted: true, manifest: at(k1), data: data(k1)},
				{id: "v1", manifest: at(k1), data: data(k1)}}},
		{name: "a HEAD S3 refused of its own data shows none",
			chain: []chainVersion{{id: "v2", manifest: at(k2), data: data(k2)},
				{id: "v1", manifest: at(k1), data: data(k1)}},
			headErr: map[string]error{chunkOf("v2"): denied}, wantErr: true},
		{name: "a HEAD S3 refused of an older version's shows none, under one that names none",
			chain: []chainVersion{{id: "v2", manifest: at(k1), claim: k1.KMSKeyID},
				{id: "v1", manifest: at(k1), data: data(k1)}},
			headErr: map[string]error{chunkOf("v1"): denied}, wantErr: true},
		// The #2638 review, round 6, 1: what it names is judged by S3's date
		// of it, as a version's own is (storedOver). Junk stored under the
		// planter's key over an object a check of the chain never sampled was
		// the key the compaction was stored under.
		{name: "data stored over under another key since its manifest, under one whose own is outside KMS",
			chain: []chainVersion{{id: "v2", manifest: at(sses3), data: data(sses3)},
				{id: "v1", manifest: at(k1), data: junk(time.Hour)}},
			over: true},
		{name: "data stored over under another key since its manifest, before a newer version's",
			chain: []chainVersion{{id: "v2", manifest: dated(k1, 2*time.Minute)},
				{id: "v1", manifest: at(k1), data: junk(time.Minute)}},
			over: true},
		{name: "data under another key stored before its manifest is its key",
			chain: []chainVersion{{id: "v2", manifest: dated(k1, 2*time.Minute)},
				{id: "v1", manifest: dated(k1, time.Minute), data: data(ka)}},
			want: ka, object: chunkOf("v1")},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f, chain := buildChain(tc.chain)
			f.headErr = tc.headErr
			merged := &Manifest{UploadID: tc.chain[0].id, Prefix: "p"}
			for _, v := range tc.chain {
				if v.data != nil && (tc.named == nil || slices.Contains(tc.named, v.id)) {
					merged.Chunks = append(merged.Chunks, ChunkEntry{S3Key: chunkOf(v.id)})
				}
			}
			if tc.chain[0].claim != "" {
				merged.Encryption = &EncryptionMetadata{DataKMSKeyID: tc.chain[0].claim}
			}
			g := NewManifestStorageGuard(f, "b", "p", tc.chain[0].id).Chain(chain)
			object, enc, err := g.CompactionKey(context.Background(), merged)
			switch {
			case tc.keys:
				require.ErrorIs(t, err, ErrCompactionKeys)
				assert.ErrorContains(t, err, k1.KMSKeyID)
				assert.ErrorContains(t, err, k2.KMSKeyID)
			case tc.over:
				require.ErrorIs(t, err, ErrDataStoredOver)
				assert.NotErrorIs(t, err, ErrCompactionKeys)
				assert.ErrorContains(t, err, chunkOf("v1"))
			case tc.wantErr:
				require.Error(t, err)
				assert.NotErrorIs(t, err, ErrCompactionKeys)
			default:
				require.NoError(t, err)
				assert.Equal(t, tc.want, enc)
				assert.Equal(t, tc.object, object)
				return
			}
			assert.Empty(t, object)
			assert.Zero(t, enc)
		})
	}
	t.Run("another upload's compaction", func(t *testing.T) {
		f, chain := buildChain([]chainVersion{{id: "v1", manifest: at(k1), data: data(k1)}})
		_, _, err := NewManifestStorageGuard(f, "b", "p", "v1").Chain(chain).CompactionKey(context.Background(),
			&Manifest{UploadID: "v9", Prefix: "p"})
		require.Error(t, err)
	})
}
