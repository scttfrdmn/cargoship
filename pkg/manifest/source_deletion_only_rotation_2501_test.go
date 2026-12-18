package manifest

import (
	"context"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestManifestStorageGuard_ADeletionOnlyVersionRecordsAKeyRotationUnderAnEncryptedOne
// pins #2501. v1 stores its data under K1; v2, a sync that only deleted
// files, names no data, records K2, and its plaintext manifest is stored
// under K2, as CargoShip stores one; v3, --encrypt-manifest, is sealed under
// K2. #2194 reads that rotation in a plaintext line, judging v2 by how its
// manifest is stored, as it has no data to be judged by. An encrypted
// version's walk below passed over v2, as it names no data, and charged the
// rotation to v3: restore and plain verify refused a genuine dataset, and a
// writer under K2 refused to build v3. v2's manifest is now the walk's
// evidence there, as #2194 has it, when it is stored under the key the
// encrypted version is sealed under. One under another key, or outside
// KMS, shows nothing of v3's key, and the walk goes on below it, as before.
func TestManifestStorageGuard_ADeletionOnlyVersionRecordsAKeyRotationUnderAnEncryptedOne(t *testing.T) {
	v1 := chainVersion{id: "v1", manifest: sealedAt(sealedK1), data: sealedData(sealedK1), claim: sealedK1.KMSKeyID}
	deletionOnly := func(stored ObjectEncryption, claim string) chainVersion {
		return chainVersion{id: "v2", manifest: sealedAt(stored), claim: claim}
	}
	sseS3 := ObjectEncryption{Algorithm: "AES256"}
	for _, tc := range []struct {
		name  string
		chain []chainVersion
		// refused is the version a read refuses, "" for none.
		refused string
	}{
		{name: "the rotation to K2, recorded by v2",
			chain: []chainVersion{{id: "v3", encrypted: true, manifest: sealedAt(sealedK2), data: sealedData(sealedK2)},
				deletionOnly(sealedK2, sealedK2.KMSKeyID), v1}},
		{name: "v3 under K3 over v2's rotation to K2",
			chain: []chainVersion{{id: "v3", encrypted: true, manifest: sealedAt(sealedK3), data: sealedData(sealedK3)},
				deletionOnly(sealedK2, sealedK2.KMSKeyID), v1},
			refused: "v3"},
		{name: "v2 stored outside KMS",
			chain: []chainVersion{{id: "v3", encrypted: true, manifest: sealedAt(sealedK2), data: sealedData(sealedK2)},
				deletionOnly(sseS3, sealedK2.KMSKeyID), v1},
			refused: "v3"},
		{name: "v2 recording no key",
			chain: []chainVersion{{id: "v3", encrypted: true, manifest: sealedAt(sealedK2), data: sealedData(sealedK2)},
				deletionOnly(sealedK2, ""), v1},
			refused: "v3"},
		// Over an encrypted version, the walk goes on to its key: v2's
		// manifest, which anyone who may use K2 can store, doesn't stand in
		// for it.
		{name: "v2 over an encrypted v1",
			chain: []chainVersion{{id: "v3", encrypted: true, manifest: sealedAt(sealedK2), data: sealedData(sealedK2)},
				deletionOnly(sealedK2, sealedK2.KMSKeyID),
				{id: "v1", encrypted: true, manifest: sealedAt(sealedK1), data: sealedData(sealedK1)}},
			refused: "v3"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, c := buildChain(tc.chain)
			verifyErr := NewManifestStorageGuard(f, "b", "p", "v3").Chain(c).CheckHead(context.Background())
			rf, rc := buildChain(tc.chain)
			g := NewManifestStorageGuard(rf, "b", "p", "v3").Chain(rc).FailReads()
			var readErr error
			for _, key := range []string{chunkOf("v3"), chunkOf("v1")} {
				if _, err := g.GetObject(context.Background(), &s3.GetObjectInput{Bucket: aws.String("b"),
					Key: aws.String(key)}); err != nil {
					readErr = err
					break
				}
			}
			if tc.refused == "" {
				require.NoError(t, verifyErr, "verify")
				require.NoError(t, readErr, "restore")
				require.NoError(t, g.Err())
				return
			}
			for what, err := range map[string]error{"verify": verifyErr, "restore": readErr} {
				require.ErrorIs(t, err, ErrManifestKeyNotTrusted, what)
				assert.Contains(t, err.Error(), "upload "+tc.refused+"'s ", what)
			}
		})
	}
}

// TestManifestStorageGuard_AWriterBuildsOnADeletionOnlyVersionsRotation is
// #2501 for a writer: a sync under K2 with --encrypt-manifest over v2, a
// deletion-only version that recorded the rotation to K2, judges the version
// it would seal as a read would, and builds on it. Under K3 it is still
// refused, naming K1, the key of the first data below.
func TestManifestStorageGuard_AWriterBuildsOnADeletionOnlyVersionsRotation(t *testing.T) {
	chain := []chainVersion{{id: "v2", manifest: sealedAt(sealedK2), claim: sealedK2.KMSKeyID},
		{id: "v1", manifest: sealedAt(sealedK1), data: sealedData(sealedK1), claim: sealedK1.KMSKeyID}}
	f, c := buildChain(chain)
	require.NoError(t, NewManifestStorageGuard(f, "b", "p", "v2").Chain(c).WriterKeys([]string{sealedK2.KMSKeyID}).
		WriterSeals(true).CheckChain(context.Background()))
	f, c = buildChain(chain)
	err := NewManifestStorageGuard(f, "b", "p", "v2").Chain(c).WriterKeys([]string{sealedK3.KMSKeyID}).
		WriterSeals(true).CheckChain(context.Background())
	require.ErrorIs(t, err, ErrManifestKeyNotTrusted)
	assert.Contains(t, err.Error(), sealedK1.KMSKeyID)
}
