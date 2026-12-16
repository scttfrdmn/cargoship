package manifest

import (
	"context"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestManifestStorageGuard_APlaintextVersionOverAnEncryptedOne pins #2232.
// The guard accepted a plaintext version whose own data object and manifest
// are stored under one KMS key, whichever key that is. Any principal of the
// account that may write to the bucket may store objects under the AWS
// managed aws/s3 key through S3, so it could plant a HEAD over an encrypted
// version with one dummy data object under aws/s3 and tombstones over the
// real files, and every reader accepted it. So could it plant a deletion-only
// HEAD under aws/s3 that records a key (#2194's rule), or a parentless
// version that names an encrypted version's objects, as a compaction names
// its ancestors', and vouches for them with its own aws/s3 data (#1618's).
//
// No CargoShip writer stores a plaintext version over an encrypted one: sync
// refuses to since v0.46.0 (#990), upload --incremental and resume since
// v0.52.0 (#1652), and a compaction can't read an encrypted manifest. So such
// a version is judged against the encrypted version's data, the dataset's
// key, not against its own: one written before v0.52.0 under another key is
// noted, as an incremental upload without --encrypt-manifest after a key
// change wrote one.
func TestManifestStorageGuard_APlaintextVersionOverAnEncryptedOne(t *testing.T) {
	k1 := ObjectEncryption{Algorithm: "aws:kms", KMSKeyID: "arn:aws:kms:us-west-2:111122223333:key/one"}
	k2 := ObjectEncryption{Algorithm: "aws:kms", KMSKeyID: "arn:aws:kms:us-west-2:111122223333:key/two"}
	// S3 reports the AWS managed key's ARN, which looks like any other.
	awsS3 := ObjectEncryption{Algorithm: "aws:kms", KMSKeyID: "arn:aws:kms:us-west-2:111122223333:key/aws-managed-s3"}
	recent := kmsManifestsSince.Add(time.Hour)
	fresh := plaintextOverEncryptedSince.Add(time.Hour)
	before := plaintextOverEncryptedSince.Add(-time.Hour)
	at := func(e ObjectEncryption, when time.Time) storedObject { return storedObject{e, when} }
	data := func(e ObjectEncryption) *storedObject { o := at(e, recent); return &o }
	encryptedV1 := chainVersion{id: "v1", encrypted: true, manifest: at(k1, recent), data: data(k1), claim: k1.KMSKeyID}

	tests := []struct {
		name      string
		chain     []chainVersion
		read      []string
		wantRefus string // the version refused, "" for none
		wantNote  string
		// keyChange: the refusal is of the encrypted version below
		// wantRefus, a change of key (#2421 review).
		keyChange bool
	}{
		{name: "a planted HEAD with data of its own under aws/s3",
			chain: []chainVersion{{id: "v2", manifest: at(awsS3, fresh), data: data(awsS3), claim: awsS3.KMSKeyID},
				encryptedV1},
			read: []string{chunkOf("v2"), chunkOf("v1")}, wantRefus: "v2"},
		{name: "the same, recording no key",
			chain: []chainVersion{{id: "v2", manifest: at(awsS3, fresh), data: data(awsS3)}, encryptedV1},
			read:  []string{chunkOf("v1")}, wantRefus: "v2"},
		{name: "a planted deletion-only HEAD under aws/s3 that records a key",
			chain: []chainVersion{{id: "v2", manifest: at(awsS3, fresh), claim: awsS3.KMSKeyID}, encryptedV1},
			read:  []string{chunkOf("v1")}, wantRefus: "v2"},
		{name: "a planted ancestor with data of its own under aws/s3, under an encrypted HEAD",
			chain: []chainVersion{{id: "v3", encrypted: true, manifest: at(k1, recent), data: data(k1), claim: k1.KMSKeyID},
				{id: "v2", manifest: at(awsS3, fresh), data: data(awsS3), claim: awsS3.KMSKeyID}, encryptedV1},
			read: []string{chunkOf("v3"), chunkOf("v1")}, wantRefus: "v2"},
		{name: "a planted version that names an encrypted version's objects and vouches with its own",
			chain: []chainVersion{{id: "x", manifest: at(awsS3, fresh), data: data(awsS3), claim: awsS3.KMSKeyID,
				foreign: []string{chunkOf("z")}, extra: map[string]storedObject{chunkOf("z"): at(k1, recent),
					UploadKey("p", "z", EncryptedManifestFileNameGZ): at(k1, recent)}}},
			read: []string{chunkOf("x"), chunkOf("z")}, wantRefus: "x"},

		{name: "a plaintext version over an encrypted one, under the dataset's key",
			chain: []chainVersion{{id: "v2", manifest: at(k1, fresh), data: data(k1), claim: k1.KMSKeyID}, encryptedV1},
			read:  []string{chunkOf("v2"), chunkOf("v1")}},
		{name: "a deletion-only version over an encrypted one, under the dataset's key",
			chain: []chainVersion{{id: "v2", manifest: at(k1, fresh), claim: k1.KMSKeyID}, encryptedV1},
			read:  []string{chunkOf("v1")}},
		// #2421 review: noted before, as written before v0.52.0, but its key
		// isn't the key v1's envelope is sealed under: a change of key.
		{name: "one under another key, written before v0.52.0, is a change of key",
			chain: []chainVersion{{id: "v2", manifest: at(k2, before), data: data(k2), claim: k2.KMSKeyID}, encryptedV1},
			read:  []string{chunkOf("v2"), chunkOf("v1")}, wantRefus: "v2", keyChange: true},
		{name: "one under another key, written since v0.52.0, is refused",
			chain: []chainVersion{{id: "v2", manifest: at(k2, fresh), data: data(k2), claim: k2.KMSKeyID}, encryptedV1},
			read:  []string{chunkOf("v2"), chunkOf("v1")}, wantRefus: "v2"},
		{name: "one not under a KMS key, written before v0.52.0, is still refused",
			chain: []chainVersion{{id: "v2", manifest: at(ObjectEncryption{Algorithm: "AES256"}, before), data: data(k1)},
				encryptedV1},
			read: []string{chunkOf("v1")}, wantRefus: "v2"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			for _, failReads := range []bool{false, true} {
				f, chain := buildChain(tc.chain)
				g := NewManifestStorageGuard(f, "b", "p", tc.chain[0].id).Chain(chain)
				if failReads {
					g.FailReads()
				}
				var readErr error
				for _, key := range tc.read {
					if _, err := g.GetObject(context.Background(), &s3.GetObjectInput{Bucket: aws.String("b"), Key: aws.String(key)}); err != nil {
						readErr = err
					}
				}
				if tc.wantRefus == "" {
					require.NoError(t, readErr)
					require.NoError(t, g.Err())
					if tc.wantNote == "" {
						assert.Empty(t, g.Notes())
					} else {
						require.Len(t, g.Notes(), 1)
						assert.Contains(t, g.Notes()[0], tc.wantNote)
					}
					continue
				}
				if tc.keyChange {
					var ke *ManifestKeyError
					require.ErrorAs(t, g.Err(), &ke)
					assert.Equal(t, "v1", ke.UploadID)
					assert.Equal(t, tc.wantRefus, ke.Over)
					assert.ErrorIs(t, g.Err(), ErrManifestKeyNotTrusted)
					continue
				}
				var ue *UnauthenticatedManifestError
				require.ErrorAs(t, g.Err(), &ue)
				assert.Equal(t, tc.wantRefus, ue.UploadID)
				assert.ErrorIs(t, g.Err(), ErrManifestDowngrade)
				if failReads {
					assert.ErrorIs(t, readErr, ErrManifestDowngrade, "a read through a refused chain fails")
				}
			}
		})
	}
}

// TestManifestStorageGuard_CheckOfAPlaintextVersionOverAnEncryptedOne pins
// #2232 for plain verify (CheckHead) and for the check sync makes of the
// chain it builds on (CheckChain), a write-only writer's too: S3 denies it a
// HEAD of the data, so it judges a version by the key the encrypted version
// below records.
func TestManifestStorageGuard_CheckOfAPlaintextVersionOverAnEncryptedOne(t *testing.T) {
	k1 := ObjectEncryption{Algorithm: "aws:kms", KMSKeyID: "arn:aws:kms:us-west-2:111122223333:key/one"}
	awsS3 := ObjectEncryption{Algorithm: "aws:kms", KMSKeyID: "arn:aws:kms:us-west-2:111122223333:key/aws-managed-s3"}
	recent := kmsManifestsSince.Add(time.Hour)
	fresh := plaintextOverEncryptedSince.Add(time.Hour)
	before := plaintextOverEncryptedSince.Add(-time.Hour)
	at := func(e ObjectEncryption, when time.Time) storedObject { return storedObject{e, when} }
	data := func(e ObjectEncryption) *storedObject { o := at(e, recent); return &o }
	encryptedV1 := chainVersion{id: "v1", encrypted: true, manifest: at(k1, recent), data: data(k1), claim: k1.KMSKeyID}
	denied := &smithy.GenericAPIError{Code: "AccessDenied", Message: "Access Denied"}
	writeOnly := map[string]error{chunkOf("v1"): denied, chunkOf("v2"): denied}

	tests := []struct {
		name      string
		chain     []chainVersion
		headErr   map[string]error
		wantRefus string
		wantClaim bool
		wantNote  string
		keyChange bool // as in TestManifestStorageGuard_APlaintextVersionOverAnEncryptedOne
	}{
		{name: "a planted HEAD with data of its own under aws/s3",
			chain:     []chainVersion{{id: "v2", manifest: at(awsS3, fresh), data: data(awsS3), claim: awsS3.KMSKeyID}, encryptedV1},
			wantRefus: "v2"},
		{name: "a planted deletion-only HEAD under aws/s3",
			chain:     []chainVersion{{id: "v2", manifest: at(awsS3, fresh), claim: awsS3.KMSKeyID}, encryptedV1},
			wantRefus: "v2"},
		{name: "write-only: a planted HEAD with data of its own under aws/s3",
			chain:   []chainVersion{{id: "v2", manifest: at(awsS3, fresh), data: data(awsS3), claim: awsS3.KMSKeyID}, encryptedV1},
			headErr: writeOnly, wantRefus: "v2", wantClaim: true},
		{name: "write-only: a planted deletion-only HEAD under aws/s3",
			chain:   []chainVersion{{id: "v2", manifest: at(awsS3, fresh), claim: awsS3.KMSKeyID}, encryptedV1},
			headErr: writeOnly, wantRefus: "v2", wantClaim: true},
		// #2421 review: noted before; stored under another key than v1's
		// envelope, it is a change of key.
		{name: "write-only: one written before v0.52.0 is a change of key",
			chain:   []chainVersion{{id: "v2", manifest: at(awsS3, before), claim: awsS3.KMSKeyID}, encryptedV1},
			headErr: writeOnly, wantRefus: "v2", keyChange: true},
		{name: "a plaintext version over an encrypted one, under the dataset's key",
			chain: []chainVersion{{id: "v2", manifest: at(k1, fresh), data: data(k1), claim: k1.KMSKeyID}, encryptedV1}},
		{name: "write-only: the same",
			chain:   []chainVersion{{id: "v2", manifest: at(k1, fresh), data: data(k1), claim: k1.KMSKeyID}, encryptedV1},
			headErr: writeOnly},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			checks := map[string]func(*ManifestStorageGuard) error{
				"CheckChain": func(g *ManifestStorageGuard) error { return g.CheckChain(context.Background()) },
			}
			if tc.headErr == nil {
				checks["CheckHead"] = func(g *ManifestStorageGuard) error { return g.CheckHead(context.Background()) }
			}
			for name, check := range checks {
				f, chain := buildChain(tc.chain)
				f.headErr = tc.headErr
				g := NewManifestStorageGuard(f, "b", "p", tc.chain[0].id).Chain(chain)
				err := check(g)
				if tc.wantRefus == "" {
					require.NoError(t, err, name)
					if tc.wantNote == "" {
						assert.Empty(t, g.Notes(), name)
					} else {
						require.Len(t, g.Notes(), 1, name)
						assert.Contains(t, g.Notes()[0], tc.wantNote, name)
					}
					continue
				}
				if tc.keyChange {
					var ke *ManifestKeyError
					require.ErrorAs(t, err, &ke, name)
					assert.Equal(t, "v1", ke.UploadID, name)
					assert.Equal(t, tc.wantRefus, ke.Over, name)
					for _, s := range []string{"--trust-manifest-key " + k1.KMSKeyID, "--trust-manifest-key " + awsS3.KMSKeyID,
						"alias/aws/s3"} {
						assert.Contains(t, err.Error(), s, name)
					}
					continue
				}
				var ue *UnauthenticatedManifestError
				require.ErrorAs(t, err, &ue, name)
				assert.Equal(t, tc.wantRefus, ue.UploadID, name)
				assert.Equal(t, tc.wantClaim, ue.Claimed, name)
				assert.ErrorIs(t, err, ErrManifestDowngrade, name)
				assert.Contains(t, err.Error(), k1.KMSKeyID, "%s: the refusal names the dataset's key", name)
			}
		})
	}
}
