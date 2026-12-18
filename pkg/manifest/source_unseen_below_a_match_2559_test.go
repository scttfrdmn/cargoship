package manifest

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// samplesGone2559 is plaintext version id under k with four chunks, the
// first three the ones the guard samples (ownSamples) and gone, deleted by
// someone who may delete objects in the bucket, and its last, kept: the one
// a read reads. It returns that one's key. gone deletes the three from f.
func samplesGone2559(id string, k ObjectEncryption) (v chainVersion, kept string, gone func(f *storageFakeS3)) {
	c := func(n string) string { return UploadKey("p", id, "shard-0/chunk-"+n+".tar.zst") }
	kept = c("3")
	v = chainVersion{id: id, manifest: sealedAt(k), data: sealedData(k), claim: k.KMSKeyID,
		foreign: []string{c("1"), c("2"), kept}, extra: map[string]storedObject{kept: sealedAt(k)}}
	return v, kept, func(f *storageFakeS3) { delete(f.objects, chunkOf(id)) }
}

// TestManifestStorageGuard_DataUnseenBelowASealedVersionIsJudgedAsItIsRead
// pins the #2559 review's R1 and R2 for reads. A sealed version's walk below
// left the versions whose data it didn't see (missing, or a HEAD S3 refused)
// to be judged as that data is read, unless data under the seal key was
// found: that ended the walk before #2515, and what it hadn't seen was
// dropped. #2515 goes on past such data, so a version below it whose
// sampled objects are gone was judged by nothing. With #2515's plant, and v1's
// three sampled objects deleted, a restore read v1's data under the
// dataset's key Kds through a version sealed under the planter's Ka with no
// flag. What the walk didn't see is now left to be judged as it is read, on
// every way the walk passes, a failed HEAD trusted on request too.
//
// R2: and that judgement is the walk's, a change of key, which needs both
// keys trusted (#2415). Trusting the key the version is sealed under alone
// got past it, and the refusal said to: so it did for a version sealed
// straight over v1.
func TestManifestStorageGuard_DataUnseenBelowASealedVersionIsJudgedAsItIsRead(t *testing.T) {
	ka, kds := sealedK1, sealedK2
	sealed := func(id string, k ObjectEncryption) chainVersion {
		return chainVersion{id: id, encrypted: true, manifest: sealedAt(k), data: sealedData(k)}
	}
	plain := func(id string, k ObjectEncryption) chainVersion {
		return chainVersion{id: id, manifest: sealedAt(k), data: sealedData(k), claim: k.KMSKeyID}
	}
	// outside2559 is a plaintext version under k whose data is outside KMS,
	// with SSE-S3: it shows no key, and is judged by how its manifest is
	// stored (claimVerdict).
	outside2559 := func(id string, k ObjectEncryption) chainVersion {
		return chainVersion{id: id, manifest: sealedAt(k), data: sealedData(ObjectEncryption{Algorithm: "AES256"}),
			claim: k.KMSKeyID}
	}
	v1, kept1, gone1 := samplesGone2559("v1", kds)
	v2, kept2, gone2 := samplesGone2559("v2", kds)
	both := []string{ka.KMSKeyID, kds.KMSKeyID}
	for _, tc := range []struct {
		name  string
		chain []chainVersion
		gone  func(*storageFakeS3)
		read  string // the object read, through the head
		trust []string
		// trustPlain is --trust-plaintext-manifest, which trusts no key.
		trustPlain bool
		// failAt is the object whose HEAD fails, "" for none, with failWith,
		// SlowDown when nil.
		failAt   string
		failWith error
		// refused: the read is refused, naming Kds below the head.
		refused bool
	}{
		{name: "the deletion-only plant over v1", chain: []chainVersion{sealed("v3", ka), deletionOnly2515("d", ka), v1},
			gone: gone1, read: kept1, refused: true},
		{name: "the deletion-only plant over v1, the planter's key trusted",
			chain: []chainVersion{sealed("v3", ka), deletionOnly2515("d", ka), v1}, gone: gone1, read: kept1,
			trust: []string{ka.KMSKeyID}, refused: true},
		{name: "the deletion-only plant over v1, both keys trusted",
			chain: []chainVersion{sealed("v3", ka), deletionOnly2515("d", ka), v1}, gone: gone1, read: kept1,
			trust: both},
		{name: "the plant with data under Ka over v1", chain: []chainVersion{sealed("v3", ka), plain("v2", ka), v1},
			gone: gone1, read: kept1, refused: true},
		{name: "the plant with data under Ka over v1, the planter's key trusted",
			chain: []chainVersion{sealed("v3", ka), plain("v2", ka), v1}, gone: gone1, read: kept1,
			trust: []string{ka.KMSKeyID}, refused: true},
		// Above a match: the matched return dropped it. v2's own check
		// refuses v2, its data unseen, for v1's data under another key than
		// its manifest's, which --trust-plaintext-manifest gets past.
		{name: "unseen data above data under the seal key, plaintext manifests trusted",
			chain: []chainVersion{sealed("v3", ka), v2, plain("v1", ka)}, gone: gone2, read: kept2, trustPlain: true,
			refused: true},
		// R2: refused before with no flag, but passed with Ka trusted.
		{name: "a version sealed straight over v1, the planter's key trusted",
			chain: []chainVersion{sealed("v3", ka), v1}, gone: gone1, read: kept1, trust: []string{ka.KMSKeyID},
			refused: true},
		{name: "a version sealed straight over v1, the dataset's key trusted",
			chain: []chainVersion{sealed("v3", ka), v1}, gone: gone1, read: kept1, trust: []string{kds.KMSKeyID},
			refused: true},
		{name: "a version sealed straight over v1, both keys trusted",
			chain: []chainVersion{sealed("v3", ka), v1}, gone: gone1, read: kept1, trust: both},
		// A HEAD of the sealed version's own data that fails is its failure
		// (#2541), which trusting its key gets past: the data below it that
		// the walk didn't see is judged as it is read then too.
		{name: "the sealed version's own HEAD failing, its key trusted",
			chain: []chainVersion{sealed("v3", ka), deletionOnly2515("d", ka), v1}, gone: gone1, read: kept1,
			trust: []string{ka.KMSKeyID}, failAt: chunkOf("v3"), refused: true},
		{name: "the sealed version's own HEAD failing, both keys trusted",
			chain: []chainVersion{sealed("v3", ka), deletionOnly2515("d", ka), v1}, gone: gone1, read: kept1,
			trust: both, failAt: chunkOf("v3")},
		// #2559 review round 2, A1: a manifest HEAD below that fails, for data
		// outside KMS (claimVerdict), trusted with --trust-plaintext-manifest,
		// is this version's failure, which trusting its key gets past: the
		// unseen data below it is judged as it is read then too.
		{name: "a manifest HEAD below failing, SlowDown, the planter's key and plaintext manifests trusted",
			chain: []chainVersion{sealed("v3", ka), outside2559("v2", ka), v1}, gone: gone1, read: kept1,
			trust: []string{ka.KMSKeyID}, trustPlain: true, failAt: UploadKey("p", "v2", ManifestFileNameGZ),
			refused: true},
		{name: "a manifest HEAD below failing, SlowDown, both keys and plaintext manifests trusted",
			chain: []chainVersion{sealed("v3", ka), outside2559("v2", ka), v1}, gone: gone1, read: kept1,
			trust: both, trustPlain: true, failAt: UploadKey("p", "v2", ManifestFileNameGZ)},
		{name: "a manifest HEAD below failing, 400, the planter's key and plaintext manifests trusted",
			chain: []chainVersion{sealed("v3", ka), outside2559("v2", ka), v1}, gone: gone1, read: kept1,
			trust: []string{ka.KMSKeyID}, trustPlain: true, failAt: UploadKey("p", "v2", ManifestFileNameGZ),
			failWith: failedHEADs2541[1].err, refused: true},
		{name: "a manifest HEAD below failing, 400, both keys and plaintext manifests trusted",
			chain: []chainVersion{sealed("v3", ka), outside2559("v2", ka), v1}, gone: gone1, read: kept1,
			trust: both, trustPlain: true, failAt: UploadKey("p", "v2", ManifestFileNameGZ),
			failWith: failedHEADs2541[1].err},
		// Genuine: the dataset's own data, all under its key.
		{name: "every key below the seal key",
			chain: []chainVersion{sealed("v3", kds), deletionOnly2515("d", kds), v1}, gone: gone1, read: kept1},
		{name: "every key below the seal key, above a match",
			chain: []chainVersion{sealed("v3", kds), v2, plain("v1", kds)}, gone: gone2, read: kept2},
		{name: "every key below the seal key, above a match, plaintext manifests trusted",
			chain: []chainVersion{sealed("v3", kds), v2, plain("v1", kds)}, gone: gone2, read: kept2, trustPlain: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, c := buildChain(tc.chain)
			tc.gone(f)
			if tc.failAt != "" {
				failure := tc.failWith
				if failure == nil {
					failure = failedHEADs2541[0].err
				}
				f.headErr = map[string]error{tc.failAt: failure}
			}
			g := NewManifestStorageGuard(f, "b", "p", tc.chain[0].id).Chain(c).TrustKeys(tc.trust).Trust(tc.trustPlain).
				FailReads()
			_, err := g.GetObject(context.Background(), &s3.GetObjectInput{Bucket: aws.String("b"), Key: aws.String(tc.read)})
			if !tc.refused {
				require.NoError(t, err)
				if len(tc.trust) > 1 {
					assert.Contains(t, strings.Join(g.Notes(), "\n"), "trusted on request (--trust-manifest-key "+
						kds.KMSKeyID+" and "+ka.KMSKeyID+")")
				}
				return
			}
			require.Error(t, err, "a read of data under %s through a version sealed under another key", kds.KMSKeyID)
			assert.ErrorIs(t, err, ErrManifestKeyNotTrusted)
			msg := err.Error()
			assert.Contains(t, msg, "upload "+tc.chain[0].id+"'s encrypted manifest")
			assert.Contains(t, msg, "is stored with SSE-KMS under "+kds.KMSKeyID+" (object "+tc.read+")")
			assert.Contains(t, msg, "a change of key is trusted only when both keys are")
			assert.Contains(t, msg, "--trust-manifest-key "+kds.KMSKeyID+" --trust-manifest-key "+ka.KMSKeyID)
		})
	}
}

// TestManifestStorageGuard_AWriterJudgesAVersionBelowWhoseDataIsUnseen is
// the #2559 review's R1 for a writer: a writer under Ka sealing over a
// plaintext version whose data it doesn't see, missing or a HEAD S3
// refused, passed over it, as it shows no key, so a writer under the
// planter's key built over the dataset's versions with their sampled
// objects deleted. A read leaves such data to be judged as it is read, and
// a writer reads none: it is judged by the key its manifest records, as a
// writer judges a plaintext version whose data it can't see (judgeClaim).
func TestManifestStorageGuard_AWriterJudgesAVersionBelowWhoseDataIsUnseen(t *testing.T) {
	ka, kds := sealedK1, sealedK2
	v1, _, gone := samplesGone2559("v1", kds)
	recordsKa, _, _ := samplesGone2559("v1", kds)
	recordsKa.claim = ka.KMSKeyID
	recordsNone, _, _ := samplesGone2559("v1", kds)
	recordsNone.claim = ""
	for _, tc := range []struct {
		name    string
		chain   []chainVersion
		trust   []string
		refused bool
		note    string
	}{
		{name: "over the deletion-only plant", chain: []chainVersion{deletionOnly2515("d", ka), v1}, refused: true},
		{name: "over the plant with data under Ka",
			chain:   []chainVersion{{id: "v2", manifest: sealedAt(ka), data: sealedData(ka), claim: ka.KMSKeyID}, v1},
			refused: true},
		{name: "over a version sealed over the plant",
			chain: []chainVersion{{id: "v3", encrypted: true, manifest: sealedAt(ka), data: sealedData(ka)},
				deletionOnly2515("d", ka), v1},
			refused: true},
		{name: "over the deletion-only plant, the dataset's key trusted",
			chain: []chainVersion{deletionOnly2515("d", ka), v1}, trust: []string{kds.KMSKeyID},
			note: "trusted on request (--trust-manifest-key " + kds.KMSKeyID + "): upload v1, a plaintext version " +
				"this writer builds on, whose data wasn't seen"},
		// The key it records is the writer's.
		{name: "v1 recording the writer's key", chain: []chainVersion{deletionOnly2515("d", ka), recordsKa}},
		// Nothing shows a key: its manifest records none. A read judges the
		// data as it is read (security.md, #2559 review round 2, A2).
		{name: "v1 recording no key", chain: []chainVersion{deletionOnly2515("d", ka), recordsNone}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, c := buildChain(tc.chain)
			gone(f)
			g := NewManifestStorageGuard(f, "b", "p", tc.chain[0].id).Chain(c).TrustKeys(tc.trust).
				WriterKeys([]string{ka.KMSKeyID}).WriterSeals(true)
			err := g.CheckChain(context.Background())
			if !tc.refused {
				require.NoError(t, err)
				if tc.note != "" {
					assert.Contains(t, strings.Join(g.Notes(), "\n"), tc.note)
				}
				return
			}
			require.ErrorIs(t, err, ErrManifestKeyNotTrusted)
			msg := err.Error()
			assert.Contains(t, msg, "the data of upload v1, a plaintext version, wasn't seen ("+chunkOf("v1"))
			assert.Contains(t, msg, "its manifest records it under KMS key "+kds.KMSKeyID)
			assert.Contains(t, msg, "--trust-manifest-key "+kds.KMSKeyID)
		})
	}
}

// TestManifestStorageGuard_CheckHeadJoinsAnOlderVersionsHiddenPartFlat pins
// the #2559 review's M1. An older version sealed over a plaintext one, whose
// walk below reached a refusal and left a version unchecked beside it
// (#2541), was returned by sealedOverPlaintextVerdict as a join of the two,
// within CheckHead's: verify lays out each part of that join that isn't a
// refusal on a line of its own (#2527), and printed the unchecked one as
// part of the refusal. Each is now a part of CheckHead's join of its own.
func TestManifestStorageGuard_CheckHeadJoinsAnOlderVersionsHiddenPartFlat(t *testing.T) {
	k := sealedK1
	chain := []chainVersion{
		{id: "v5", encrypted: true, manifest: sealedAt(k), data: sealedData(k)},
		{id: "v4", encrypted: true, manifest: sealedAt(k), data: sealedData(k)},
		{id: "v3", manifest: sealedAt(k), data: sealedData(k), claim: k.KMSKeyID},
		{id: "v2", manifest: sealedAt(sealedK3), data: sealedData(sealedK3), claim: sealedK3.KMSKeyID},
	}
	f, c := buildChain(chain)
	f.headErr = map[string]error{chunkOf("v3"): failedHEADs2541[0].err}
	err := NewManifestStorageGuard(f, "b", "p", "v5").Chain(c).CheckHead(context.Background())
	require.Error(t, err)
	joined, ok := err.(interface{ Unwrap() []error })
	require.True(t, ok, "a join: %v", err)
	var refusal *ManifestKeyError
	var unchecked *ManifestUncheckedError
	for _, part := range joined.Unwrap() {
		assert.NotEqual(t, "*errors.joinError", fmt.Sprintf("%T", part), "no join within the join: %v", part)
		switch e := part.(type) {
		case *ManifestKeyError:
			refusal = e
		case *ManifestUncheckedError:
			unchecked = e
		}
	}
	require.NotNil(t, refusal, "v4's refusal, for v2's key: %v", err)
	assert.Equal(t, "v4", refusal.UploadID)
	require.NotNil(t, unchecked, "v4's walk left v3 unchecked: %v", err)
	assert.Equal(t, "v3", unchecked.Below)
}

// TestManifestStorageGuard_CheckHeadSaysAHEADRefusedBelowAMatchWasntChecked
// pins the #2559 review's round 2, M3. Since #2515 a sealed version's walk
// goes on past data under the seal key, to the versions below it, and leaves
// one whose data it doesn't see to be judged as it is read. CheckHead
// returned nil when data was found, so plain verify said nothing of a
// version below a match whose HEAD S3 refused, as it does for a caller
// without s3:ListBucket: "not checked", which the docs say it reports, wasn't
// said. It returns that HEAD's refusal now. A missing object is named by
// Missing, and data was found, so that is still nil, not "no data object it
// looked for was found".
func TestManifestStorageGuard_CheckHeadSaysAHEADRefusedBelowAMatchWasntChecked(t *testing.T) {
	ka, kds := sealedK1, sealedK2
	forbidden := sdkHeadError(http.StatusForbidden, "Forbidden", "Forbidden")
	sealed := func(id string, k ObjectEncryption) chainVersion {
		return chainVersion{id: id, encrypted: true, manifest: sealedAt(k), data: sealedData(k)}
	}
	plain := func(id string, k ObjectEncryption) chainVersion {
		return chainVersion{id: id, manifest: sealedAt(k), data: sealedData(k), claim: k.KMSKeyID}
	}
	belowAMatch := []chainVersion{sealed("v3", ka), plain("v2", ka), plain("v1", kds)}
	overASealed := []chainVersion{sealed("v3", ka), plain("v2", ka), sealed("v1", ka)}
	for _, tc := range []struct {
		name   string
		chain  []chainVersion
		denied string   // the object whose HEAD S3 refuses
		gone   []string // the objects deleted
		// refused: CheckHead returns the refusal of denied's HEAD; nil
		// otherwise.
		refused bool
	}{
		{name: "below a match, refused", chain: belowAMatch, denied: chunkOf("v1"), refused: true},
		{name: "below a match, missing", chain: belowAMatch, gone: []string{chunkOf("v1")}},
		{name: "over a version sealed under the seal key, refused", chain: overASealed, denied: chunkOf("v2"),
			refused: true},
		{name: "over a version sealed under the seal key, missing", chain: overASealed, gone: []string{chunkOf("v2")}},
		{name: "missing above a match, refused below it",
			chain:  []chainVersion{sealed("v4", ka), plain("v3", ka), plain("v2", ka), plain("v1", kds)},
			denied: chunkOf("v1"), gone: []string{chunkOf("v3")}, refused: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, c := buildChain(tc.chain)
			for _, k := range tc.gone {
				delete(f.objects, k)
			}
			if tc.denied != "" {
				f.headErr = map[string]error{tc.denied: forbidden}
			}
			g := NewManifestStorageGuard(f, "b", "p", tc.chain[0].id).Chain(c)
			err := g.CheckHead(context.Background())
			assert.Equal(t, tc.gone, g.Missing(), "each object found missing is named")
			if !tc.refused {
				require.NoError(t, err, "data was found, and what is missing is named by Missing")
				return
			}
			require.Error(t, err, "the HEAD of %s that S3 refused", tc.denied)
			assert.ErrorIs(t, err, forbidden)
			assert.True(t, IsAccessDenied(err), "verify's \"not checked\" with no retry hint: %v", err)
			assert.NotErrorIs(t, err, ErrDataObjectMissing, "data was found")
		})
	}
}
