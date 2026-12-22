package manifest

import (
	"context"
	"testing"
	"time"

	"github.com/aws/smithy-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestManifestStorageGuard_DataKey pins what #2614's compaction is stored
// under: the KMS key the guard finds the data the chain's newest version
// decides stored under, its own first, then each older version's, and not
// the key its manifest's content records, with the object it found it on
// and the algorithm S3 reported (#2614 review: aws:kms:dsse was dropped).
func TestManifestStorageGuard_DataKey(t *testing.T) {
	k1 := ObjectEncryption{Algorithm: "aws:kms", KMSKeyID: "arn:aws:kms:us-west-2:111122223333:key/one"}
	k2 := ObjectEncryption{Algorithm: "aws:kms", KMSKeyID: "arn:aws:kms:us-west-2:111122223333:key/two"}
	dsse := ObjectEncryption{Algorithm: "aws:kms:dsse", KMSKeyID: "arn:aws:kms:us-west-2:111122223333:key/three"}
	sses3 := ObjectEncryption{Algorithm: "AES256"}
	recent := kmsManifestsSince.Add(time.Hour)
	at := func(e ObjectEncryption) storedObject { return storedObject{e, recent} }
	data := func(e ObjectEncryption) *storedObject { o := at(e); return &o }
	denied := &smithy.GenericAPIError{Code: "AccessDenied", Message: "Access Denied"}

	tests := []struct {
		name    string
		chain   []chainVersion
		headErr map[string]error
		want    ObjectEncryption
		object  string
		wantErr bool
	}{
		{name: "its own data's key, not the one it records",
			chain: []chainVersion{{id: "v2", manifest: at(k2), data: data(k2), claim: k1.KMSKeyID},
				{id: "v1", manifest: at(k1), data: data(k1)}},
			want: k2, object: chunkOf("v2")},
		{name: "an older version's, for one that names no data",
			chain: []chainVersion{{id: "v2", manifest: at(k2), claim: k2.KMSKeyID},
				{id: "v1", manifest: at(k1), data: data(k1), claim: k1.KMSKeyID}},
			want: k1, object: chunkOf("v1")},
		{name: "an older version's, past its own outside KMS",
			chain: []chainVersion{{id: "v2", manifest: at(sses3), data: data(sses3)},
				{id: "v1", manifest: at(k1), data: data(k1)}},
			want: k1, object: chunkOf("v1")},
		{name: "a dual-layer key, as S3 reports it",
			chain: []chainVersion{{id: "v1", manifest: at(dsse), data: data(dsse)}},
			want:  dsse, object: chunkOf("v1")},
		{name: "none, for data outside KMS that records a key",
			chain: []chainVersion{{id: "v1", manifest: at(k1), data: data(sses3), claim: k1.KMSKeyID}}},
		{name: "a sealed version's is its envelope's",
			chain: []chainVersion{{id: "v1", encrypted: true, manifest: at(k1), data: data(k1)}}},
		{name: "a HEAD S3 refused shows none",
			chain:   []chainVersion{{id: "v1", manifest: at(k1), data: data(k1)}},
			headErr: map[string]error{chunkOf("v1"): denied}, wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f, chain := buildChain(tc.chain)
			f.headErr = tc.headErr
			object, enc, err := NewManifestStorageGuard(f, "b", "p", tc.chain[0].id).Chain(chain).DataKey(context.Background())
			if tc.wantErr {
				require.Error(t, err)
				assert.Empty(t, object)
				assert.Zero(t, enc)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, enc)
			assert.Equal(t, tc.object, object)
		})
	}
	t.Run("no chain, no key", func(t *testing.T) {
		object, enc, err := NewManifestStorageGuard(&storageFakeS3{}, "b", "p", "v1").DataKey(context.Background())
		require.NoError(t, err)
		assert.Empty(t, object)
		assert.Zero(t, enc)
	})
}
