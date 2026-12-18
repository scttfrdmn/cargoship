package manifest

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// deletionOnly2515 is a version that names no data and records key for it,
// its manifest stored under key, as a sync that only deleted files under key
// writes one, and as anyone who may write to the bucket and use key stores
// one.
func deletionOnly2515(id string, key ObjectEncryption) chainVersion {
	return chainVersion{id: id, manifest: sealedAt(key), claim: key.KMSKeyID}
}

// TestManifestStorageGuard_ADeletionOnlyVersionDoesntHideAKeyBelow pins
// #2515 against #2501's reading of a deletion-only version, as the read
// walk below a version sealed over plaintext ones has it. A version that
// names no data and records a KMS key, its manifest stored under the key the
// version over it is sealed under, shows that key as data under it does
// (#2501). It ended the walk: so anyone who may write to the bucket and use
// a key Ka stored such a version over the dataset's versions under its key
// Kds, and a version sealed under Ka over it, say one that tombstones files,
// and every read accepted it, as #2515's plant with data of its own was.
// The walk now goes on below it, as it does past data under the seal key,
// and Kds is refused unless both keys are trusted (#2415). A dataset's own
// rotation by a sync that only deleted files looks the same, and needs what
// any key change needs. Every way the walk ends goes through what a HEAD
// that failed on the way left unchecked (#2541): the walk that ended at the
// deletion-only version dropped it.
func TestManifestStorageGuard_ADeletionOnlyVersionDoesntHideAKeyBelow(t *testing.T) {
	ka, kds := sealedK1, sealedK2
	sealed := func(id string, k ObjectEncryption) chainVersion {
		return chainVersion{id: id, encrypted: true, manifest: sealedAt(k), data: sealedData(k)}
	}
	plain := func(id string, k ObjectEncryption) chainVersion {
		return chainVersion{id: id, manifest: sealedAt(k), data: sealedData(k), claim: k.KMSKeyID}
	}
	plant := []chainVersion{sealed("v3", ka), deletionOnly2515("d", ka), plain("v1", kds)}
	both := "trusted on request (--trust-manifest-key " + kds.KMSKeyID + " and " + ka.KMSKeyID + ")"
	for _, tc := range []struct {
		name  string
		chain []chainVersion
		trust []string
		// failAt is the data object whose HEAD fails, "" for none.
		failAt string
		// refused: the version at the head is refused for Kds, below.
		refused bool
		// unchecked is the version below whose data's key wasn't shown, ""
		// for none.
		unchecked string
		note      string
	}{
		{name: "the plant", chain: plant, refused: true},
		{name: "the plant, the planter's key trusted", chain: plant, trust: []string{ka.KMSKeyID}, refused: true},
		{name: "the plant, the dataset's key trusted", chain: plant, trust: []string{kds.KMSKeyID}, refused: true},
		{name: "the plant, both keys trusted", chain: plant, trust: []string{ka.KMSKeyID, kds.KMSKeyID}, note: both},
		{name: "two deletion-only versions over the dataset's",
			chain:   []chainVersion{sealed("v4", ka), deletionOnly2515("d2", ka), deletionOnly2515("d", ka), plain("v1", kds)},
			refused: true},
		{name: "the plant over a plaintext version under the planter's key",
			chain:   []chainVersion{sealed("v4", ka), deletionOnly2515("d", ka), plain("v2", ka), plain("v1", kds)},
			refused: true},
		// #2541: a HEAD below the deletion-only version that fails hides the
		// key there, which no flag names.
		{name: "the plant, a HEAD of the data below failing", chain: plant, failAt: chunkOf("v1"), unchecked: "v1"},
		{name: "the plant, a HEAD of the data below failing, both keys trusted", chain: plant,
			trust: []string{ka.KMSKeyID, kds.KMSKeyID}, failAt: chunkOf("v1"), unchecked: "v1"},
		// And one above it: the walk that ended at the deletion-only version
		// dropped what it had left unchecked.
		{name: "the plant, a HEAD of the data above the deletion-only version failing",
			chain:  []chainVersion{sealed("v4", ka), plain("v2", ka), deletionOnly2515("d", ka), plain("v1", kds)},
			failAt: chunkOf("v2"), refused: true, unchecked: "v2"},
		{name: "the same, the dataset's data under the planter's key",
			chain:  []chainVersion{sealed("v4", ka), plain("v2", ka), deletionOnly2515("d", ka), plain("v1", ka)},
			failAt: chunkOf("v2"), unchecked: "v2"},
		// Unchanged.
		{name: "every key below the seal key",
			chain: []chainVersion{sealed("v3", ka), deletionOnly2515("d", ka), plain("v1", ka)}},
		{name: "nothing below it", chain: []chainVersion{sealed("v3", ka), deletionOnly2515("d", ka)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			head := tc.chain[0].id
			fail := func(f *storageFakeS3) {
				if tc.failAt != "" {
					f.headErr = map[string]error{tc.failAt: failedHEADs2541[1].err}
				}
			}
			f, c := buildChain(tc.chain)
			fail(f)
			g := NewManifestStorageGuard(f, "b", "p", head).Chain(c).TrustKeys(tc.trust)
			verify := g.CheckHead(ctx)
			verifyNotes := g.Notes()

			f, c = buildChain(tc.chain)
			fail(f)
			g = NewManifestStorageGuard(f, "b", "p", head).Chain(c).TrustKeys(tc.trust).FailReads()
			_, read := g.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String("b"), Key: aws.String(chunkOf(head))})
			if read != nil && g.Err() != nil {
				read = g.Err()
			}
			readNotes := g.Notes()

			for _, r := range []struct {
				what  string
				err   error
				notes []string
			}{{"verify", verify, verifyNotes}, {"restore", read, readNotes}} {
				if !tc.refused && tc.unchecked == "" {
					require.NoError(t, r.err, r.what)
					if tc.note != "" {
						assert.Contains(t, strings.Join(r.notes, "\n"), tc.note, r.what)
					}
					continue
				}
				require.Error(t, r.err, r.what)
				msg := r.err.Error()
				assert.Contains(t, msg, "upload "+head+"'s encrypted manifest", r.what)
				if tc.refused {
					assert.ErrorIs(t, r.err, ErrManifestKeyNotTrusted, r.what)
					assert.Contains(t, msg, "is stored with SSE-KMS under "+kds.KMSKeyID, r.what)
					assert.Contains(t, msg, "--trust-manifest-key "+kds.KMSKeyID, r.what)
					assert.Contains(t, msg, "a change of key is trusted only when both keys are", r.what)
				} else {
					assert.NotErrorIs(t, r.err, ErrManifestKeyNotTrusted, r.what)
				}
				assert.NotContains(t, msg, "But first run it again", r.what)
				var ue *ManifestUncheckedError
				if tc.unchecked == "" {
					assert.False(t, errors.As(r.err, &ue), "%s: nothing is left unchecked: %v", r.what, r.err)
					continue
				}
				require.ErrorAs(t, r.err, &ue, r.what)
				assert.Equal(t, tc.unchecked, ue.Below, r.what)
				assert.NotContains(t, ue.Error(), "--trust-", r.what)
			}
		})
	}
}

// TestManifestStorageGuard_AWriterJudgesTheKeysBelowADeletionOnlyPlant is
// #2515 against #2501 for a writer: a sync under Ka with --encrypt-manifest
// over a deletion-only version under Ka judges the key of the data below it,
// Kds, as a read of what it would write does, and refuses it unless Kds is
// trusted. #2501 built on it with no flag, and wrote a version every read
// refuses now.
func TestManifestStorageGuard_AWriterJudgesTheKeysBelowADeletionOnlyPlant(t *testing.T) {
	ka, kds := sealedK1, sealedK2
	plain := func(id string, k ObjectEncryption) chainVersion {
		return chainVersion{id: id, manifest: sealedAt(k), data: sealedData(k), claim: k.KMSKeyID}
	}
	for _, tc := range []struct {
		name    string
		chain   []chainVersion
		trust   []string
		refused string // the version whose data's key, Kds, is refused
		note    string
	}{
		{name: "over the deletion-only version",
			chain: []chainVersion{deletionOnly2515("d", ka), plain("v1", kds)}, refused: "v1"},
		{name: "over the deletion-only version, the dataset's key trusted",
			chain: []chainVersion{deletionOnly2515("d", ka), plain("v1", kds)}, trust: []string{kds.KMSKeyID},
			note: "trusted on request (--trust-manifest-key " + kds.KMSKeyID + "): the data of upload v1"},
		{name: "over a version sealed over it",
			chain: []chainVersion{{id: "v3", encrypted: true, manifest: sealedAt(ka), data: sealedData(ka)},
				deletionOnly2515("d", ka), plain("v1", kds)},
			refused: "v1"},
		{name: "every key below the writer's",
			chain: []chainVersion{deletionOnly2515("d", ka), plain("v1", ka)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, c := buildChain(tc.chain)
			g := NewManifestStorageGuard(f, "b", "p", tc.chain[0].id).Chain(c).TrustKeys(tc.trust).
				WriterKeys([]string{ka.KMSKeyID}).WriterSeals(true)
			err := g.CheckChain(context.Background())
			if tc.refused == "" {
				require.NoError(t, err)
				joined := strings.Join(g.Notes(), "\n")
				if tc.note != "" {
					assert.Contains(t, joined, tc.note)
				}
				return
			}
			require.ErrorIs(t, err, ErrManifestKeyNotTrusted)
			assert.Contains(t, err.Error(), "the data of upload "+tc.refused+", "+chunkOf(tc.refused))
			assert.Contains(t, err.Error(), "is stored under KMS key "+kds.KMSKeyID)
			assert.Contains(t, err.Error(), "--trust-manifest-key "+kds.KMSKeyID)
		})
	}
}

// TestManifestStorageGuard_ARotationsFailedHEADIsNamedWhereARetryCanPassIt
// pins where the #2507 review round 2's M1 hint goes with #2515. A HEAD of a
// deletion-only version's manifest that failed shows nothing either way, and
// a retry that shows it stored under the seal key passes the version only
// when nothing below shows a key: the refusal for a manifest below trusted
// for its data outside KMS (#2404 review 2), which says to run it again
// first, and names the HEAD. A key shown below is judged whatever the
// deletion-only version shows, so its refusal doesn't (a retry is refused
// the same way): TestManifestStorageGuard_AFailedHEADOfARotationsManifestIsntAKeyChange.
func TestManifestStorageGuard_ARotationsFailedHEADIsNamedWhereARetryCanPassIt(t *testing.T) {
	rotation := UploadKey("p", "v2", ManifestFileNameGZ)
	sseS3 := ObjectEncryption{Algorithm: "AES256"}
	chain := []chainVersion{
		{id: "v3", encrypted: true, manifest: sealedAt(sealedK2), data: sealedData(sealedK2)},
		deletionOnly2515("v2", sealedK2),
		// Its manifest stored outside KMS while it records K1, and its data
		// outside KMS: refused, and trusted with --trust-plaintext-manifest.
		{id: "v1", manifest: sealedAt(sseS3), data: sealedData(sseS3), claim: sealedK1.KMSKeyID},
	}
	for _, failed := range failedHEADs2541 {
		t.Run(failed.name, func(t *testing.T) {
			read := func(retry bool) error {
				f, c := buildChain(chain)
				if !retry {
					f.headErr = map[string]error{rotation: failed.err}
				}
				g := NewManifestStorageGuard(f, "b", "p", "v3").Chain(c).Trust(true).FailReads()
				_, err := g.GetObject(context.Background(), &s3.GetObjectInput{Bucket: aws.String("b"),
					Key: aws.String(chunkOf("v3"))})
				return err
			}
			err := read(false)
			require.ErrorIs(t, err, ErrManifestKeyNotTrusted)
			msg := err.Error()
			assert.Contains(t, msg, "upload v3's encrypted manifest")
			assert.Contains(t, msg, "But first run it again: upload v2, below it, names no data and records a KMS key for it")
			assert.Contains(t, msg, "a HEAD of that manifest failed: HEAD s3://b/"+rotation)
			require.NoError(t, read(true), "the retry shows v2 rotated the dataset to K2")
		})
	}
}
