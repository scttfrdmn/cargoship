package manifest

import (
	"context"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestManifestStorageGuard_CheckChainReview pins the #1634 review's findings
// for the check sync makes of the chain it builds on (#1629). A plaintext HEAD
// planted over a version whose data sync can't see was accepted: when the
// data was gone, the version went unjudged; and when S3 refused the HEAD (a
// write-only writer), it was judged by the key its own manifest records, and
// a planted one records none. Such a version is now judged by the key the
// nearest version records, when its own records none, as the data it decides
// is the nearest version's.
func TestManifestStorageGuard_CheckChainReview(t *testing.T) {
	k1 := ObjectEncryption{Algorithm: "aws:kms", KMSKeyID: "arn:aws:kms:us-west-2:111122223333:key/one"}
	sses3 := ObjectEncryption{Algorithm: "AES256"}
	recent := kmsManifestsSince.Add(time.Hour)
	at := func(e ObjectEncryption) storedObject { return storedObject{e, recent} }
	data := func(e ObjectEncryption) *storedObject { o := at(e); return &o }
	denied := &smithy.GenericAPIError{Code: "AccessDenied", Message: "Access Denied"}
	gone := &types.NotFound{}

	planted := chainVersion{id: "v2", manifest: at(sses3)}
	tests := []struct {
		name      string
		chain     []chainVersion
		headErr   map[string]error
		wantRefus string
	}{
		{name: "a planted HEAD over a version whose data is gone",
			chain:   []chainVersion{planted, {id: "v1", manifest: at(k1), data: data(k1), claim: k1.KMSKeyID}},
			headErr: map[string]error{chunkOf("v1"): gone}, wantRefus: "v2"},
		{name: "write-only: a planted HEAD that records no key",
			chain:   []chainVersion{planted, {id: "v1", manifest: at(k1), data: data(k1), claim: k1.KMSKeyID}},
			headErr: map[string]error{chunkOf("v1"): denied}, wantRefus: "v2"},
		{name: "write-only: the same over an encrypted version",
			chain: []chainVersion{planted,
				{id: "v1", encrypted: true, manifest: at(k1), data: data(k1), claim: k1.KMSKeyID}},
			headErr: map[string]error{chunkOf("v1"): denied}, wantRefus: "v2"},
		{name: "write-only: a deletion-only version that records no key",
			chain: []chainVersion{{id: "v2", manifest: at(k1)},
				{id: "v1", manifest: at(k1), data: data(k1), claim: k1.KMSKeyID}},
			headErr: map[string]error{chunkOf("v1"): denied}},
		{name: "a genuine version whose data is gone",
			chain:   []chainVersion{{id: "v1", manifest: at(k1), data: data(k1), claim: k1.KMSKeyID}},
			headErr: map[string]error{chunkOf("v1"): gone}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f, chain := buildChain(tc.chain)
			f.headErr = tc.headErr
			err := NewManifestStorageGuard(f, "b", "p", tc.chain[0].id).Chain(chain).CheckChain(context.Background())
			if tc.wantRefus == "" {
				require.NoError(t, err)
				return
			}
			var ue *UnauthenticatedManifestError
			require.ErrorAs(t, err, &ue)
			assert.Equal(t, tc.wantRefus, ue.UploadID)
			assert.ErrorIs(t, err, ErrManifestDowngrade)
			assert.NotErrorIs(t, err, ErrManifestUnchecked)
		})
	}
}

// TestManifestStorageGuard_CheckChainStopsAtTheFirstDenial pins what sync's
// check costs a write-only writer, which makes it every cycle: S3 refuses it
// every HEAD of its data, so the guard stops looking at a version's data at
// the first refusal rather than trying each object it samples, each at two
// keys.
func TestManifestStorageGuard_CheckChainStopsAtTheFirstDenial(t *testing.T) {
	k1 := ObjectEncryption{Algorithm: "aws:kms", KMSKeyID: "arn:aws:kms:us-west-2:111122223333:key/one"}
	recent := kmsManifestsSince.Add(time.Hour)
	data := storedObject{k1, recent}
	denied := &smithy.GenericAPIError{Code: "AccessDenied", Message: "Access Denied"}
	more := []string{UploadKey("p", "v1", "shard-0/chunk-1.tar.zst"), UploadKey("p", "v1", "shard-0/chunk-2.tar.zst")}
	f, chain := buildChain([]chainVersion{{id: "v1", manifest: storedObject{k1, recent}, data: &data, foreign: more,
		extra: map[string]storedObject{more[0]: data, more[1]: data}, claim: k1.KMSKeyID}})
	require.Len(t, chain.versions[0].own, 3, "the version names three objects of its own")
	f.headErr = map[string]error{chunkOf("v1"): denied, more[0]: denied, more[1]: denied}
	require.NoError(t, NewManifestStorageGuard(f, "b", "p", "v1").Chain(chain).CheckChain(context.Background()))
	assert.Equal(t, 3, f.heads, "its first object, at its key and its legacy one, then its manifest")
}
