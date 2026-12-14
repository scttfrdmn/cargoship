package manifest

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// sampledVersion is a version of a chain in the #1634 review's tests: its
// manifest, and each chunk it names, newest first. A chunk with no
// storedObject isn't there.
type sampledVersion struct {
	id        string
	encrypted bool
	manifest  storedObject
	chunks    []*storedObject
	legacy    bool // its chunks are stored at the pre-#1012 "p//uploads/…" keys (#1105)
}

// chunkN is version id's nth chunk key, as its manifest names it.
func chunkN(id string, n int) string {
	return UploadKey("p", id, fmt.Sprintf("shard-0/chunk-%d.tar.zst", n))
}

// legacyChunkN is where a pre-#1012 archive stored chunkN.
func legacyChunkN(id string, n int) string {
	return fmt.Sprintf("p//uploads/%s/shard-0/chunk-%d.tar.zst", id, n)
}

// sampledChain stores vs in a fake S3 and returns it with the ReadChain a read
// of vs[0] resolves.
func sampledChain(vs []sampledVersion) (*storageFakeS3, *ReadChain) {
	f := &storageFakeS3{objects: map[string]storedObject{}, headErr: map[string]error{}}
	var ms []*Manifest
	srcs := map[string]ManifestSource{}
	for i, v := range vs {
		m := &Manifest{UploadID: v.id, Prefix: "p"}
		if i+1 < len(vs) {
			m.PreviousManifestID = vs[i+1].id // as ResolveChain resolves it
		}
		for n, c := range v.chunks {
			m.Chunks = append(m.Chunks, ChunkEntry{S3Key: chunkN(v.id, n)})
			if c == nil {
				continue
			}
			key := chunkN(v.id, n)
			if v.legacy {
				key = legacyChunkN(v.id, n)
			}
			f.objects[key] = *c
		}
		name := ManifestFileNameGZ
		if v.encrypted {
			name = EncryptedManifestFileNameGZ
		}
		key := UploadKey("p", v.id, name)
		f.objects[key] = v.manifest
		srcs[v.id] = ManifestSource{Bucket: "b", Key: key, Encrypted: v.encrypted}
		ms = append(ms, m)
	}
	return f, NewReadChain("p", ms, srcs)
}

// TestManifestStorageGuard_ReviewOfTheChainCheck pins findings of the #1634
// review of how the guard samples each version's data:
//
//   - An archive written before #1012 stored its objects at "p//uploads/…"
//     (#1105). The guard HEADed only the key the manifest resolves to, so
//     every version's data looked missing and a plaintext HEAD planted over
//     such a chain passed.
//   - Without s3:ListBucket, S3 answers a HEAD of a missing object with 403.
//     The guard refused the whole chain for it, so one lost object blocked
//     every read.
//   - When the one object sampled was missing, the version it would have
//     judged went unjudged, so a planted HEAD over it passed.
//
// The guard now tries the legacy key, takes a 403 for an object it can't
// see, samples up to three objects of a version, and judges a version none
// of whose samples it could see against that version's objects as they are
// read.
func TestManifestStorageGuard_ReviewOfTheChainCheck(t *testing.T) {
	k1 := ObjectEncryption{Algorithm: "aws:kms", KMSKeyID: "arn:aws:kms:us-west-2:111122223333:key/one"}
	k2 := ObjectEncryption{Algorithm: "aws:kms", KMSKeyID: "arn:aws:kms:us-west-2:111122223333:key/two"}
	sses3 := ObjectEncryption{Algorithm: "AES256"}
	recent := kmsManifestsSince.Add(time.Hour)
	at := func(e ObjectEncryption) storedObject { return storedObject{e, recent} }
	obj := func(e ObjectEncryption) *storedObject { o := at(e); return &o }
	forbidden := &smithy.GenericAPIError{Code: "Forbidden", Message: "Forbidden"}

	tests := []struct {
		name      string
		chain     []sampledVersion
		forbid    []string // HEADs of these keys get 403 (a missing key without s3:ListBucket)
		read      []string
		wantRefus string
	}{
		{name: "a planted HEAD over a legacy-slashed archive",
			chain: []sampledVersion{{id: "v2", manifest: at(sses3)},
				{id: "v1", encrypted: true, manifest: at(k1), chunks: []*storedObject{obj(k1)}, legacy: true}},
			read: []string{legacyChunkN("v1", 0)}, wantRefus: "v2"},
		{name: "a genuine legacy-slashed chain",
			chain: []sampledVersion{{id: "v2", manifest: at(k1), chunks: []*storedObject{obj(k1)}, legacy: true},
				{id: "v1", manifest: at(k1), chunks: []*storedObject{obj(k1)}, legacy: true}},
			read: []string{legacyChunkN("v1", 0), legacyChunkN("v2", 0)}},
		{name: "a missing first object that S3 answers 403 for",
			chain: []sampledVersion{{id: "v2", manifest: at(k1), chunks: []*storedObject{obj(k1)}},
				{id: "v1", manifest: at(k1), chunks: []*storedObject{nil, obj(k1)}}},
			forbid: []string{chunkN("v1", 0), legacyChunkN("v1", 0)},
			read:   []string{chunkN("v1", 1), chunkN("v2", 0)}},
		{name: "a planted HEAD over a version whose first object is missing",
			chain: []sampledVersion{{id: "v2", manifest: at(sses3)},
				{id: "v1", manifest: at(k1), chunks: []*storedObject{nil, obj(k1)}}},
			read: []string{chunkN("v1", 1)}, wantRefus: "v2"},
		{name: "the same, S3 answering 403 for it",
			chain: []sampledVersion{{id: "v2", manifest: at(sses3)},
				{id: "v1", manifest: at(k1), chunks: []*storedObject{nil, obj(k1)}}},
			forbid: []string{chunkN("v1", 0), legacyChunkN("v1", 0)},
			read:   []string{chunkN("v1", 1)}, wantRefus: "v2"},
		{name: "a planted HEAD over a version whose sampled objects are all missing",
			chain: []sampledVersion{{id: "v2", manifest: at(sses3)},
				{id: "v1", encrypted: true, manifest: at(k1), chunks: []*storedObject{nil, nil, nil, obj(k1)}}},
			read: []string{chunkN("v1", 3)}, wantRefus: "v2"},
		{name: "a key change over a version whose first object is missing",
			chain: []sampledVersion{{id: "v3", manifest: at(k2)},
				{id: "v2", manifest: at(k2), chunks: []*storedObject{nil, obj(k2)}},
				{id: "v1", manifest: at(k1), chunks: []*storedObject{obj(k1)}}},
			read: []string{chunkN("v1", 0), chunkN("v2", 1)}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f, chain := sampledChain(tc.chain)
			for _, k := range tc.forbid {
				f.headErr[k] = forbidden
			}
			g := NewManifestStorageGuard(f, "b", "p", tc.chain[0].id).Chain(chain).FailReads()
			var readErr error
			for _, key := range tc.read {
				if _, err := g.GetObject(context.Background(), &s3.GetObjectInput{Bucket: aws.String("b"), Key: aws.String(key)}); err != nil {
					readErr = errors.Join(readErr, err)
				}
			}
			if tc.wantRefus == "" {
				require.NoError(t, readErr)
				require.NoError(t, g.Err())
				return
			}
			var ue *UnauthenticatedManifestError
			require.ErrorAs(t, g.Err(), &ue)
			assert.Equal(t, tc.wantRefus, ue.UploadID)
			assert.ErrorIs(t, readErr, ErrManifestDowngrade)
		})
	}
}

// TestManifestStorageGuard_CheckHeadReview pins the #1634 review's findings
// for plain verify: CheckHead said "the data object isn't there" when the
// object sampled was missing though an older version's was found, and when
// the version's data was at its legacy key.
func TestManifestStorageGuard_CheckHeadReview(t *testing.T) {
	k1 := ObjectEncryption{Algorithm: "aws:kms", KMSKeyID: "k1"}
	sses3 := ObjectEncryption{Algorithm: "AES256"}
	recent := kmsManifestsSince.Add(time.Hour)
	at := func(e ObjectEncryption) storedObject { return storedObject{e, recent} }
	obj := func(e ObjectEncryption) *storedObject { o := at(e); return &o }
	for _, tc := range []struct {
		name      string
		chain     []sampledVersion
		wantRefus bool
		wantErr   string
	}{
		{name: "an older version's data that isn't under KMS was found",
			chain: []sampledVersion{{id: "v2", manifest: at(sses3), chunks: []*storedObject{nil}},
				{id: "v1", manifest: at(sses3), chunks: []*storedObject{obj(sses3)}}}},
		{name: "a legacy-slashed archive's data",
			chain: []sampledVersion{{id: "v1", manifest: at(k1), chunks: []*storedObject{obj(k1)}, legacy: true}}},
		{name: "a planted HEAD over a legacy-slashed archive",
			chain: []sampledVersion{{id: "v2", manifest: at(sses3)},
				{id: "v1", encrypted: true, manifest: at(k1), chunks: []*storedObject{obj(k1)}, legacy: true}},
			wantRefus: true},
		{name: "a second object sampled when the first is missing",
			chain:     []sampledVersion{{id: "v1", manifest: at(sses3), chunks: []*storedObject{nil, obj(k1)}}},
			wantRefus: true},
		{name: "nothing found anywhere",
			chain:   []sampledVersion{{id: "v1", manifest: at(sses3), chunks: []*storedObject{nil}}},
			wantErr: "isn't there"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, chain := sampledChain(tc.chain)
			err := NewManifestStorageGuard(f, "b", "p", tc.chain[0].id).Chain(chain).CheckHead(context.Background())
			switch {
			case tc.wantRefus:
				assert.ErrorIs(t, err, ErrManifestDowngrade)
			case tc.wantErr != "":
				assert.ErrorContains(t, err, tc.wantErr)
				assert.NotErrorIs(t, err, ErrManifestDowngrade)
			default:
				assert.NoError(t, err)
			}
		})
	}
}
