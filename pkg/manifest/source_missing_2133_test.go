package manifest

import (
	"context"
	"testing"
	"time"

	"github.com/aws/smithy-go"
	"github.com/stretchr/testify/assert"
)

// TestManifestStorageGuard_Missing pins #2133: plain verify's HEADs found a
// data object missing, and verify said only "Manifest storage: not checked"
// and passed. Missing names each object S3 has at none of the keys a read
// looks for it at, and CheckHead's error says when that is why it found no
// data. A HEAD S3 refuses shows nothing missing: S3 refuses a HEAD of a
// missing object to a caller without s3:ListBucket, and of one outside the
// caller's policy.
func TestManifestStorageGuard_Missing(t *testing.T) {
	k1 := ObjectEncryption{Algorithm: "aws:kms", KMSKeyID: "k1"}
	sses3 := ObjectEncryption{Algorithm: "AES256"}
	recent := kmsManifestsSince.Add(time.Hour)
	at := func(e ObjectEncryption) storedObject { return storedObject{e, recent} }
	obj := func(e ObjectEncryption) *storedObject { o := at(e); return &o }
	forbidden := &smithy.GenericAPIError{Code: "Forbidden", Message: "Forbidden"}
	internal := &smithy.GenericAPIError{Code: "InternalError", Message: "We encountered an internal error. Please try again."}
	for _, tc := range []struct {
		name        string
		chain       []sampledVersion
		denied      []string // keys S3 refuses a HEAD of
		failing     []string // keys whose HEAD fails otherwise: S3's 500
		wantMissing []string
		wantErr     bool // CheckHead's error wraps ErrDataObjectMissing
		wantFailure bool // CheckHead's error is the 500 (#2140 review)
	}{
		{name: "the one object sampled",
			chain:       []sampledVersion{{id: "v1", manifest: at(sses3), chunks: []*storedObject{nil}}},
			wantMissing: []string{chunkN("v1", 0)}, wantErr: true},
		{name: "three sampled, and no more",
			chain:       []sampledVersion{{id: "v1", manifest: at(sses3), chunks: []*storedObject{nil, nil, nil, nil}}},
			wantMissing: []string{chunkN("v1", 0), chunkN("v1", 1), chunkN("v1", 2)}, wantErr: true},
		{name: "the first sampled, when the second is found",
			chain:       []sampledVersion{{id: "v1", manifest: at(sses3), chunks: []*storedObject{nil, obj(sses3)}}},
			wantMissing: []string{chunkN("v1", 0)}},
		{name: "the first sampled, when the second is under a KMS key",
			chain:       []sampledVersion{{id: "v1", manifest: at(k1), chunks: []*storedObject{nil, obj(k1)}}},
			wantMissing: []string{chunkN("v1", 0)}},
		{name: "an older version's, newest first",
			chain: []sampledVersion{{id: "v2", manifest: at(sses3), chunks: []*storedObject{nil, obj(sses3)}},
				{id: "v1", manifest: at(sses3), chunks: []*storedObject{nil}}},
			wantMissing: []string{chunkN("v2", 0), chunkN("v1", 0)}},
		{name: "none at its legacy key, where it is",
			chain: []sampledVersion{{id: "v1", manifest: at(sses3), chunks: []*storedObject{obj(sses3)}, legacy: true}}},
		{name: "none when S3 refuses the HEAD",
			chain:  []sampledVersion{{id: "v1", manifest: at(sses3), chunks: []*storedObject{nil}}},
			denied: []string{chunkN("v1", 0)}},
		{name: "none when S3 refuses the HEAD at the legacy key",
			chain:  []sampledVersion{{id: "v1", manifest: at(sses3), chunks: []*storedObject{nil}}},
			denied: []string{legacyChunkN("v1", 0)}},
		{name: "the one before a refused HEAD, which ends the search",
			chain:       []sampledVersion{{id: "v1", manifest: at(sses3), chunks: []*storedObject{nil, nil, nil}}},
			denied:      []string{chunkN("v1", 1)},
			wantMissing: []string{chunkN("v1", 0)}},
		{name: "none of an encrypted manifest's, which takes no HEAD",
			chain: []sampledVersion{{id: "v1", encrypted: true, manifest: at(k1), chunks: []*storedObject{nil}}}},
		// A HEAD that fails otherwise doesn't show the object gone: S3 may
		// have it. The guard stops there, and CheckHead returns the failure.
		{name: "none when the HEAD fails otherwise",
			chain:   []sampledVersion{{id: "v1", manifest: at(sses3), chunks: []*storedObject{nil, nil}}},
			failing: []string{chunkN("v1", 0)}, wantFailure: true},
		{name: "none when the HEAD at the legacy key fails otherwise, where it may be",
			chain:   []sampledVersion{{id: "v1", manifest: at(sses3), chunks: []*storedObject{nil, nil}}},
			failing: []string{legacyChunkN("v1", 0)}, wantFailure: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, chain := sampledChain(tc.chain)
			for _, k := range tc.denied {
				f.headErr[k] = forbidden
			}
			for _, k := range tc.failing {
				f.headErr[k] = internal
			}
			g := NewManifestStorageGuard(f, "b", "p", tc.chain[0].id).Chain(chain)
			err := g.CheckHead(context.Background())
			assert.Equal(t, tc.wantMissing, g.Missing())
			if tc.wantFailure {
				assert.ErrorIs(t, err, internal)
			}
			if tc.wantErr {
				assert.ErrorIs(t, err, ErrDataObjectMissing)
				assert.ErrorContains(t, err, "HEAD s3://b/"+tc.wantMissing[0]+": the data object isn't there")
				return
			}
			assert.NotErrorIs(t, err, ErrDataObjectMissing)
		})
	}
}
