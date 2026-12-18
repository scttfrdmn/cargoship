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
// pins #2501, as #2515 judges it. v1 stores its data under K1; v2, a sync
// that only deleted files, names no data, records K2, and its plaintext
// manifest is stored under K2, as CargoShip stores one; v3,
// --encrypt-manifest, is sealed under K2. #2194 reads that rotation in a
// plaintext line, judging v2 by how its manifest is stored, as it has no
// data to be judged by. v2's manifest is an encrypted version's walk's
// evidence there too, when it is stored under the key the encrypted version
// is sealed under: as data under that key, not an end to the walk (#2515).
// Anyone who may use K2 can store it, so v1's data under K1 below it is
// judged, and the rotation is a change of key, which needs both keys
// trusted, or a full version. #2501 ended the walk at v2, which passed a
// plant of v2 under a key its planter may use over the dataset's versions
// under its own (TestManifestStorageGuard_ADeletionOnlyVersionDoesntHideAKeyBelow).
// One under another key, or outside KMS, shows nothing of v3's key, as
// before.
func TestManifestStorageGuard_ADeletionOnlyVersionRecordsAKeyRotationUnderAnEncryptedOne(t *testing.T) {
	v1 := chainVersion{id: "v1", manifest: sealedAt(sealedK1), data: sealedData(sealedK1), claim: sealedK1.KMSKeyID}
	deletionOnly := func(stored ObjectEncryption, claim string) chainVersion {
		return chainVersion{id: "v2", manifest: sealedAt(stored), claim: claim}
	}
	sseS3 := ObjectEncryption{Algorithm: "AES256"}
	for _, tc := range []struct {
		name  string
		chain []chainVersion
		trust []string
		// refused is the version a read refuses, "" for none.
		refused string
	}{
		// #2515: a change of key, as v2 shows K2 and v1's data K1.
		{name: "the rotation to K2, recorded by v2",
			chain: []chainVersion{{id: "v3", encrypted: true, manifest: sealedAt(sealedK2), data: sealedData(sealedK2)},
				deletionOnly(sealedK2, sealedK2.KMSKeyID), v1},
			refused: "v3"},
		{name: "the rotation to K2, the new key trusted",
			chain: []chainVersion{{id: "v3", encrypted: true, manifest: sealedAt(sealedK2), data: sealedData(sealedK2)},
				deletionOnly(sealedK2, sealedK2.KMSKeyID), v1},
			trust: []string{sealedK2.KMSKeyID}, refused: "v3"},
		{name: "the rotation to K2, both keys trusted",
			chain: []chainVersion{{id: "v3", encrypted: true, manifest: sealedAt(sealedK2), data: sealedData(sealedK2)},
				deletionOnly(sealedK2, sealedK2.KMSKeyID), v1},
			trust: []string{sealedK1.KMSKeyID, sealedK2.KMSKeyID}},
		// The rotation over data of the dataset under K2 already.
		{name: "v2 under K2 over v1 under K2",
			chain: []chainVersion{{id: "v3", encrypted: true, manifest: sealedAt(sealedK2), data: sealedData(sealedK2)},
				deletionOnly(sealedK2, sealedK2.KMSKeyID),
				{id: "v1", manifest: sealedAt(sealedK2), data: sealedData(sealedK2), claim: sealedK2.KMSKeyID}}},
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
			verifyErr := NewManifestStorageGuard(f, "b", "p", "v3").Chain(c).TrustKeys(tc.trust).
				CheckHead(context.Background())
			rf, rc := buildChain(tc.chain)
			g := NewManifestStorageGuard(rf, "b", "p", "v3").Chain(rc).TrustKeys(tc.trust).FailReads()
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

// TestManifestStorageGuard_AWriterJudgesTheKeyBelowADeletionOnlyVersionsRotation
// is #2501 for a writer, as #2515 judges it: a sync under K2 with
// --encrypt-manifest over v2, a deletion-only version that recorded the
// rotation to K2, judges the version it would seal as a read would, by v1's
// data under K1 below v2, and builds on it only with K1 trusted. #2501 built
// on it with no flag, and wrote a version each read refuses until both keys
// are trusted. Under K3 it is refused, naming K1, as before.
func TestManifestStorageGuard_AWriterJudgesTheKeyBelowADeletionOnlyVersionsRotation(t *testing.T) {
	chain := []chainVersion{{id: "v2", manifest: sealedAt(sealedK2), claim: sealedK2.KMSKeyID},
		{id: "v1", manifest: sealedAt(sealedK1), data: sealedData(sealedK1), claim: sealedK1.KMSKeyID}}
	for _, tc := range []struct {
		name    string
		writer  ObjectEncryption
		trust   []string
		refused bool
	}{
		{name: "under K2", writer: sealedK2, refused: true},
		{name: "under K2, K1 trusted", writer: sealedK2, trust: []string{sealedK1.KMSKeyID}},
		{name: "under K3", writer: sealedK3, refused: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, c := buildChain(chain)
			err := NewManifestStorageGuard(f, "b", "p", "v2").Chain(c).WriterKeys([]string{tc.writer.KMSKeyID}).
				TrustKeys(tc.trust).WriterSeals(true).CheckChain(context.Background())
			if !tc.refused {
				require.NoError(t, err)
				return
			}
			require.ErrorIs(t, err, ErrManifestKeyNotTrusted)
			assert.Contains(t, err.Error(), "the data of upload v1, "+chunkOf("v1"))
			assert.Contains(t, err.Error(), "--trust-manifest-key "+sealedK1.KMSKeyID)
		})
	}
}
