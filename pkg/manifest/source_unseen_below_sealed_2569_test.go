package manifest

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// assertUnseenBelow2569 checks that err leaves upload sealed unchecked for the
// data of upload below, which wasn't seen, whatever is trusted (#2569): it
// names no trust flag, and names both ways out, storing the missing objects
// again and writing a full version.
func assertUnseenBelow2569(t *testing.T, err error, sealed, below string) {
	t.Helper()
	require.Error(t, err, "upload %s, sealed over upload %s, whose data wasn't seen", sealed, below)
	assert.ErrorIs(t, err, ErrManifestUnchecked)
	assert.NotErrorIs(t, err, ErrManifestKeyNotTrusted, "no key is refused: none is shown")
	ue := uncheckedBelow2569(err, sealed)
	require.NotNil(t, ue, "upload %s is left unchecked: %v", sealed, err)
	assert.Equal(t, below, ue.Below)
	msg := ue.Error()
	assert.Contains(t, msg, "upload "+sealed+"'s encrypted manifest")
	assert.Contains(t, msg, "the data of upload "+below+", a plaintext version below it")
	assert.Contains(t, msg, "wasn't seen")
	assert.Contains(t, msg, "no trust flag gets past this")
	assert.Contains(t, msg, "store upload "+below+"'s missing data objects again")
	assert.Contains(t, msg, "or write a full version, which builds on none "+fullVersionWays)
	assert.NotContains(t, msg, "--trust-manifest-key", "no flag gets past it, so none is named")
	assert.NotContains(t, msg, "--trust-plaintext-manifest")
}

// uncheckedBelow2569 is the ManifestUncheckedError in err that leaves upload
// sealed unchecked for a version below it (#2541, #2569), nil when none does.
func uncheckedBelow2569(err error, sealed string) *ManifestUncheckedError {
	var ue *ManifestUncheckedError
	if errors.As(err, &ue) && ue.UploadID == sealed && ue.Below != "" {
		return ue
	}
	var parts []error
	switch e := err.(type) {
	case interface{ Unwrap() []error }:
		parts = e.Unwrap()
	case interface{ Unwrap() error }:
		parts = []error{e.Unwrap()}
	}
	for _, p := range parts {
		if ue := uncheckedBelow2569(p, sealed); ue != nil {
			return ue
		}
	}
	return nil
}

// deniedReader2573 and deniedWriter2573 are the way past a version below
// whose HEAD S3 refused, for a reader and for a writer, when its objects are
// there (#2573 review round 2, N5): the permission, then running it again.
const (
	deniedReader2573 = "If they are there, S3 refused this reader: give it s3:GetObject on them, and kms:Decrypt on " +
		"their key, and run it again. If you deleted or lost them"
	deniedWriter2573 = "If they are there, S3 refused this writer: give it s3:GetObject on them, and kms:Decrypt on " +
		"their key, and run it again. If you deleted or lost them"
)

// assertDenied2573 checks that ue, a version left unchecked for a version
// below, says S3 refused the HEAD when denied, with the permission to give,
// and names no permission otherwise.
func assertDenied2573(t *testing.T, ue *ManifestUncheckedError, denied bool) {
	t.Helper()
	require.NotNil(t, ue)
	assert.Equal(t, denied, ue.Denied, "whether S3 refused the HEAD (403)")
	if denied {
		assert.Contains(t, ue.Error(), deniedReader2573)
		return
	}
	assert.NotContains(t, ue.Error(), "s3:GetObject", "objects missing: no permission gets past it")
}

// TestManifestStorageGuard_AnUnseenVersionBelowASealedOneLeavesItUnchecked
// pins #2569 (option 1, the project owner's decision): a version below a
// version sealed over plaintext ones, down to the first encrypted version,
// none of whose data the guard sees (its sampled objects missing, or a HEAD
// of them S3 refused), leaves the sealed version unchecked for every read,
// whatever is trusted, as #2541 leaves it for a HEAD that failed. A version
// whose data isn't seen shows no key (#1634), so with every version below the
// sealed one unseen the walk passed on the seal key alone: anyone who may
// store objects and delete them made a version sealed under their key, over
// the dataset's own under its key, read for its own data, the plant's
// payload, with no flag and no note (#2559's round-2 review, R4).
//
// Shapes D (straight over v1), A (over a deletion-only plant) and B (over a
// plant with data under Ka), each reading the sealed version's own data, v1's
// kept data, and with each trust flag. Also a version between two matches, two
// sealed levels, and the genuine dataset G1, all under its key: the decision's
// accepted cost is that it reads only once the missing objects are stored
// again or a full version is written.
func TestManifestStorageGuard_AnUnseenVersionBelowASealedOneLeavesItUnchecked(t *testing.T) {
	ka, kds := sealedK1, sealedK2
	sealed := func(id string, k ObjectEncryption) chainVersion {
		return chainVersion{id: id, encrypted: true, manifest: sealedAt(k), data: sealedData(k)}
	}
	plain := func(id string, k ObjectEncryption) chainVersion {
		return chainVersion{id: id, manifest: sealedAt(k), data: sealedData(k), claim: k.KMSKeyID}
	}
	// outside is a plaintext version under k whose data is outside KMS, with
	// SSE-S3: it shows no key, and is judged by how its manifest is stored
	// (claimVerdict).
	outside := func(id string, k ObjectEncryption) chainVersion {
		return chainVersion{id: id, manifest: sealedAt(k), data: sealedData(ObjectEncryption{Algorithm: "AES256"}),
			claim: k.KMSKeyID}
	}
	forbidden := sdkHeadError(http.StatusForbidden, "Forbidden", "Forbidden")
	v1, kept1, gone1 := samplesGone2559("v1", kds)
	v2, kept2, gone2 := samplesGone2559("v2", kds)
	v2a, _, gone2a := samplesGone2559("v2", ka)
	trusts := []struct {
		name  string
		keys  []string
		plain bool
	}{
		{name: "nothing trusted"},
		{name: "the seal key trusted", keys: []string{ka.KMSKeyID}},
		{name: "both keys trusted", keys: []string{ka.KMSKeyID, kds.KMSKeyID}},
		{name: "the seal key and plaintext manifests trusted", keys: []string{ka.KMSKeyID}, plain: true},
		{name: "both keys and plaintext manifests trusted", keys: []string{ka.KMSKeyID, kds.KMSKeyID}, plain: true},
	}
	for _, tc := range []struct {
		name  string
		chain []chainVersion
		gone  func(*storageFakeS3)
		// denied is the object whose HEAD S3 refuses with 403, as it does a
		// missing object for a caller without s3:ListBucket, in place of
		// gone.
		denied string
		// failAt is an object whose HEAD fails with failWith besides: a
		// failure the trust flags get past, which the unseen version's
		// refusal stands for (#2541).
		failAt   string
		failWith error
		read     string // the object read through the head
		below    string // the version below whose data wasn't seen
		// plainOnly: the walk reaches the version below only with
		// --trust-plaintext-manifest, past a version above it whose
		// manifest's HEAD failed, which refuses the read otherwise.
		plainOnly bool
	}{
		{name: "D: straight over v1, the sealed version's own data", chain: []chainVersion{sealed("v3", ka), v1},
			gone: gone1, read: chunkOf("v3"), below: "v1"},
		{name: "D: straight over v1, v1's data", chain: []chainVersion{sealed("v3", ka), v1}, gone: gone1, read: kept1,
			below: "v1"},
		{name: "D: S3 refusing the HEAD of v1's first object", chain: []chainVersion{sealed("v3", ka), plain("v1", kds)},
			denied: chunkOf("v1"), read: chunkOf("v3"), below: "v1"},
		{name: "A: over a deletion-only plant, the sealed version's own data",
			chain: []chainVersion{sealed("v3", ka), deletionOnly2515("d", ka), v1}, gone: gone1, read: chunkOf("v3"),
			below: "v1"},
		{name: "A: over a deletion-only plant, v1's data",
			chain: []chainVersion{sealed("v3", ka), deletionOnly2515("d", ka), v1}, gone: gone1, read: kept1, below: "v1"},
		{name: "B: over a plant with data under Ka, the sealed version's own data",
			chain: []chainVersion{sealed("v3", ka), plain("v2", ka), v1}, gone: gone1, read: chunkOf("v3"), below: "v1"},
		{name: "B: over a plant with data under Ka, the plant's data",
			chain: []chainVersion{sealed("v3", ka), plain("v2", ka), v1}, gone: gone1, read: chunkOf("v2"), below: "v1"},
		{name: "unseen between two matches", chain: []chainVersion{sealed("v4", ka), plain("v3", ka), v2, plain("v1", ka)},
			gone: gone2, read: chunkOf("v4"), below: "v2"},
		{name: "two sealed levels over it, the newest one's own data",
			chain: []chainVersion{sealed("v5", ka), sealed("v4", ka), plain("v3", ka), v1}, gone: gone1,
			read: chunkOf("v5"), below: "v1"},
		{name: "above an encrypted version under the seal key",
			chain: []chainVersion{sealed("v3", ka), v2a, sealed("v1", ka)}, gone: gone2a, read: chunkOf("v3"), below: "v2"},
		{name: "unseen above a match, its own data", chain: []chainVersion{sealed("v3", ka), v2, plain("v1", ka)},
			gone: gone2, read: kept2, below: "v2"},
		// #2559 review: the sealed version's own HEAD failing, and a manifest
		// HEAD below failing (round 2, A1), each a failure the trust flags
		// get past.
		{name: "its own HEAD failing too", chain: []chainVersion{sealed("v3", ka), deletionOnly2515("d", ka), v1},
			gone: gone1, failAt: chunkOf("v3"), failWith: failedHEADs2541[0].err, read: kept1, below: "v1"},
		{name: "a manifest HEAD below failing too, SlowDown", chain: []chainVersion{sealed("v3", ka), outside("v2", ka), v1},
			gone: gone1, failAt: UploadKey("p", "v2", ManifestFileNameGZ), failWith: failedHEADs2541[0].err,
			read: chunkOf("v3"), below: "v1", plainOnly: true},
		{name: "a manifest HEAD below failing too, 400", chain: []chainVersion{sealed("v3", ka), outside("v2", ka), v1},
			gone: gone1, failAt: UploadKey("p", "v2", ManifestFileNameGZ), failWith: failedHEADs2541[1].err,
			read: chunkOf("v3"), below: "v1", plainOnly: true},
		// G1: the dataset's own versions, all under its key, one of which
		// has lost its sampled objects. The decision's accepted cost.
		{name: "G1: over a deletion-only version under the dataset's key",
			chain: []chainVersion{sealed("v3", kds), deletionOnly2515("d", kds), v1}, gone: gone1, read: kept1,
			below: "v1"},
		{name: "G1: a genuine dataset under one key", chain: []chainVersion{sealed("v4", kds), plain("v3", kds), v2,
			plain("v1", kds)}, gone: gone2, read: chunkOf("v4"), below: "v2"},
	} {
		for _, tr := range trusts {
			if tc.plainOnly && !tr.plain {
				continue
			}
			t.Run(tc.name+", "+tr.name, func(t *testing.T) {
				f, c := buildChain(tc.chain)
				if tc.gone != nil {
					tc.gone(f)
				}
				f.headErr = map[string]error{}
				if tc.denied != "" {
					f.headErr[tc.denied] = forbidden
				}
				if tc.failAt != "" {
					f.headErr[tc.failAt] = tc.failWith
				}
				g := NewManifestStorageGuard(f, "b", "p", tc.chain[0].id).Chain(c).TrustKeys(tr.keys).Trust(tr.plain).
					FailReads()
				_, err := g.GetObject(context.Background(), &s3.GetObjectInput{Bucket: aws.String("b"), Key: aws.String(tc.read)})
				sealedID := tc.chain[0].id
				if tc.name == "two sealed levels over it, the newest one's own data" {
					sealedID = "v4" // the one sealed over the plaintext versions
				}
				assertUnseenBelow2569(t, err, sealedID, tc.below)
				assertDenied2573(t, uncheckedBelow2569(err, sealedID), tc.denied != "")
				if tc.denied != "" {
					assert.Contains(t, err.Error(), "HEAD s3://b/"+tc.denied+": ", "the HEAD S3 refused is named")
					assert.Contains(t, err.Error(), forbidden.Error())
					assert.False(t, IsAccessDenied(err), "the guard's refusal, not S3's: %v", err)
				}
			})
		}
	}
}

// TestManifestStorageGuard_PlainVerifySaysAnUnseenVersionBelowLeftItUnchecked
// is #2569 for plain verify (CheckHead): it reads no data, but says the
// sealed version is unchecked, with the ways out, beside naming each object
// missing (#2133). With a 403 it names the HEAD S3 refused.
func TestManifestStorageGuard_PlainVerifySaysAnUnseenVersionBelowLeftItUnchecked(t *testing.T) {
	ka, kds := sealedK1, sealedK2
	forbidden := sdkHeadError(http.StatusForbidden, "Forbidden", "Forbidden")
	sealed := chainVersion{id: "v3", encrypted: true, manifest: sealedAt(ka), data: sealedData(ka)}
	plainV1 := chainVersion{id: "v1", manifest: sealedAt(kds), data: sealedData(kds), claim: kds.KMSKeyID}
	t.Run("missing", func(t *testing.T) {
		f, c := buildChain([]chainVersion{sealed, deletionOnly2515("d", ka), plainV1})
		delete(f.objects, chunkOf("v1"))
		g := NewManifestStorageGuard(f, "b", "p", "v3").Chain(c).TrustKeys([]string{ka.KMSKeyID, kds.KMSKeyID})
		err := g.CheckHead(context.Background())
		assertUnseenBelow2569(t, err, "v3", "v1")
		assertDenied2573(t, uncheckedBelow2569(err, "v3"), false)
		assert.Equal(t, []string{chunkOf("v1")}, g.Missing(), "the object missing is named")
		assert.NotErrorIs(t, err, ErrDataObjectMissing, "data was found: v3's own")
	})
	t.Run("a HEAD S3 refused", func(t *testing.T) {
		f, c := buildChain([]chainVersion{sealed, deletionOnly2515("d", ka), plainV1})
		f.headErr = map[string]error{chunkOf("v1"): forbidden}
		g := NewManifestStorageGuard(f, "b", "p", "v3").Chain(c)
		err := g.CheckHead(context.Background())
		assertUnseenBelow2569(t, err, "v3", "v1")
		assertDenied2573(t, uncheckedBelow2569(err, "v3"), true)
		assert.Contains(t, err.Error(), "HEAD s3://b/"+chunkOf("v1")+": ")
		assert.Contains(t, err.Error(), forbidden.Error())
		assert.False(t, IsAccessDenied(err), "the guard's refusal, not S3's: %v", err)
		assert.Empty(t, g.Missing())
	})
}

// TestManifestStorageGuard_PlainVerifySaysAnOlderSealedVersionOverAnUnseenOneIsUnchecked
// is #2569 for an older version sealed over plaintext ones, as plain verify
// sees it: its walk past a match to a version whose data wasn't seen, its
// objects missing or a HEAD of them refused, leaves it unchecked, under a
// sealed HEAD or a plaintext one, as for the HEAD's own walk. #2559's round-3
// review (N3) found CheckHead silent for a 403 there: it said what the HEAD's
// walk left unseen only.
func TestManifestStorageGuard_PlainVerifySaysAnOlderSealedVersionOverAnUnseenOneIsUnchecked(t *testing.T) {
	ka, kds := sealedK1, sealedK2
	forbidden := sdkHeadError(http.StatusForbidden, "Forbidden", "Forbidden")
	sealed := func(id string) chainVersion {
		return chainVersion{id: id, encrypted: true, manifest: sealedAt(ka), data: sealedData(ka)}
	}
	plain := func(id string, k ObjectEncryption) chainVersion {
		return chainVersion{id: id, manifest: sealedAt(k), data: sealedData(k), claim: k.KMSKeyID}
	}
	for _, tc := range []struct {
		name   string
		head   chainVersion
		denied bool // S3 refuses the HEAD of v2's object, in place of its being missing
	}{
		{name: "under a sealed HEAD, v2's object missing", head: sealed("v5")},
		{name: "under a sealed HEAD, a HEAD S3 refused", head: sealed("v5"), denied: true},
		{name: "under a plaintext HEAD, v2's object missing", head: plain("v5", ka)},
		{name: "under a plaintext HEAD, a HEAD S3 refused", head: plain("v5", ka), denied: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, c := buildChain([]chainVersion{tc.head, sealed("v4"), plain("v3", ka), plain("v2", kds)})
			if tc.denied {
				f.headErr = map[string]error{chunkOf("v2"): forbidden}
			} else {
				delete(f.objects, chunkOf("v2"))
			}
			g := NewManifestStorageGuard(f, "b", "p", "v5").Chain(c).TrustKeys([]string{ka.KMSKeyID, kds.KMSKeyID})
			err := g.CheckHead(context.Background())
			assertUnseenBelow2569(t, err, "v4", "v2")
			assertDenied2573(t, uncheckedBelow2569(err, "v4"), tc.denied)
			if tc.denied {
				assert.Contains(t, err.Error(), "HEAD s3://b/"+chunkOf("v2")+": ", "the HEAD S3 refused is named")
				assert.Contains(t, err.Error(), forbidden.Error())
				assert.False(t, IsAccessDenied(err), "the guard's refusal, not S3's: %v", err)
				assert.Empty(t, g.Missing())
				return
			}
			assert.Equal(t, []string{chunkOf("v2")}, g.Missing(), "the object missing is named")
		})
	}
}

// TestManifestStorageGuard_AnUnseenVersionWithNoSealedVersionOverItIsTolerated
// is the other side of #2569: #1634's tolerance of lost objects holds where
// no version is sealed over plaintext ones. A plaintext chain whose version
// lost its sampled objects reads, and so does a version sealed over an
// encrypted one, and a sealed version whose own data is the data unseen.
func TestManifestStorageGuard_AnUnseenVersionWithNoSealedVersionOverItIsTolerated(t *testing.T) {
	kds := sealedK2
	v1, kept1, gone1 := samplesGone2559("v1", kds)
	plain := func(id string) chainVersion {
		return chainVersion{id: id, manifest: sealedAt(kds), data: sealedData(kds), claim: kds.KMSKeyID}
	}
	sealed := func(id string) chainVersion {
		return chainVersion{id: id, encrypted: true, manifest: sealedAt(kds), data: sealedData(kds)}
	}
	for _, tc := range []struct {
		name  string
		chain []chainVersion
		gone  func(*storageFakeS3)
		read  string
	}{
		{name: "a plaintext chain", chain: []chainVersion{plain("v2"), v1}, gone: gone1, read: chunkOf("v2")},
		{name: "a plaintext chain, the version's kept data", chain: []chainVersion{plain("v2"), v1}, gone: gone1,
			read: kept1},
		{name: "a sealed version whose own data is unseen", chain: []chainVersion{sealed("v3"), plain("v2")},
			gone: func(f *storageFakeS3) { delete(f.objects, chunkOf("v3")) }, read: chunkOf("v2")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, c := buildChain(tc.chain)
			tc.gone(f)
			g := NewManifestStorageGuard(f, "b", "p", tc.chain[0].id).Chain(c).FailReads()
			_, err := g.GetObject(context.Background(), &s3.GetObjectInput{Bucket: aws.String("b"), Key: aws.String(tc.read)})
			require.NoError(t, err)
			assert.NoError(t, g.Err())
		})
	}
}

// TestManifestStorageGuard_AWriterDoesntBuildOverAnUnseenVersionBelowASealedOne
// is #2569 for a writer. Reads leave a version sealed over plaintext ones
// unchecked, whatever is trusted, when a version below it isn't seen; a
// writer judged such a version by the key its manifest records (#2559
// review, R1), so it built a version that every read refuses, under its own
// key too, and a planter re-storing the version's manifest to record their
// key got past that. It refuses now, as for a HEAD below that failed
// (#2541), naming no flag, and the ways out: store the missing objects
// again, or write a full version, which builds on none. #2573's review, N1:
// with S3 refusing the HEAD (403) as well as with the objects missing, and
// for an agent run with a config (TrustListedIn), whose way to a full version
// is the command its refusal names at its end.
func TestManifestStorageGuard_AWriterDoesntBuildOverAnUnseenVersionBelowASealedOne(t *testing.T) {
	ka, kds := sealedK1, sealedK2
	v1, _, gone := samplesGone2559("v1", kds)
	recordsKa, _, _ := samplesGone2559("v1", kds)
	recordsKa.claim = ka.KMSKeyID
	recordsNone, _, _ := samplesGone2559("v1", kds)
	recordsNone.claim = ""
	sealed := chainVersion{id: "v3", encrypted: true, manifest: sealedAt(ka), data: sealedData(ka)}
	// single is v1 with one data object, whose HEAD S3 refuses in the denied
	// rows: nothing else of it is looked for.
	single := chainVersion{id: "v1", manifest: sealedAt(kds), data: sealedData(kds), claim: kds.KMSKeyID}
	forbidden := sdkHeadError(http.StatusForbidden, "Forbidden", "Forbidden")
	const where = "the fleet config's trust_manifest_keys"
	for _, tc := range []struct {
		name  string
		chain []chainVersion
		seals bool // the writer would seal over a plaintext HEAD
		trust []string
		// denied: S3 refuses the HEAD of v1's object (403), as it does a
		// missing object for a caller without s3:ListBucket, in place of
		// v1's sampled objects being missing.
		denied bool
		fleet  bool // an agent run with a config (TrustListedIn)
	}{
		{name: "sealing over the deletion-only plant", chain: []chainVersion{deletionOnly2515("d", ka), v1}, seals: true},
		{name: "sealing over the deletion-only plant, a HEAD S3 refused",
			chain: []chainVersion{deletionOnly2515("d", ka), single}, seals: true, denied: true},
		{name: "sealing over the deletion-only plant, an agent run with a config",
			chain: []chainVersion{deletionOnly2515("d", ka), v1}, seals: true, fleet: true},
		{name: "over a version sealed over it, a HEAD S3 refused",
			chain: []chainVersion{sealed, deletionOnly2515("d", ka), single}, denied: true},
		{name: "over a version sealed over it, an agent run with a config",
			chain: []chainVersion{sealed, deletionOnly2515("d", ka), v1}, fleet: true},
		{name: "sealing over it, the dataset's key trusted", chain: []chainVersion{deletionOnly2515("d", ka), v1},
			seals: true, trust: []string{kds.KMSKeyID}},
		{name: "sealing over v1 recording the writer's key", chain: []chainVersion{deletionOnly2515("d", ka), recordsKa},
			seals: true},
		{name: "sealing over v1 recording no key", chain: []chainVersion{deletionOnly2515("d", ka), recordsNone},
			seals: true},
		{name: "over a version sealed over it", chain: []chainVersion{sealed, deletionOnly2515("d", ka), v1}},
		{name: "over a version sealed over it, the dataset's key trusted",
			chain: []chainVersion{sealed, deletionOnly2515("d", ka), v1}, trust: []string{kds.KMSKeyID}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, c := buildChain(tc.chain)
			if tc.denied {
				f.headErr = map[string]error{chunkOf("v1"): forbidden}
			} else {
				gone(f)
			}
			g := NewManifestStorageGuard(f, "b", "p", tc.chain[0].id).Chain(c).TrustKeys(tc.trust).Trust(true).
				WriterKeys([]string{ka.KMSKeyID}).WriterSeals(tc.seals)
			if tc.fleet {
				g = g.TrustListedIn(where)
			}
			err := g.CheckChain(context.Background())
			require.Error(t, err, "a writer doesn't build a version every read refuses")
			assert.ErrorIs(t, err, ErrManifestUnchecked)
			msg := err.Error()
			assert.Contains(t, msg, "upload v1")
			assert.Contains(t, msg, "wasn't seen")
			assert.Contains(t, msg, "no flag gets past this")
			assert.Contains(t, msg, "store upload v1's missing data objects again")
			if tc.fleet {
				assert.Contains(t, msg, "or write a full version, which builds on none "+fleetFullVersionWay)
				assert.NotContains(t, msg, fullVersionWays, "the agent's way to a full version is the command it names")
			} else {
				assert.Contains(t, msg, "or write a full version, which builds on none "+fullVersionWays)
			}
			if tc.denied {
				assert.Contains(t, msg, "HEAD s3://b/"+chunkOf("v1")+": ", "the HEAD S3 refused is named")
				assert.Contains(t, msg, forbidden.Error())
				assert.False(t, IsAccessDenied(err), "the guard's refusal, not S3's: %v", err)
				assert.Contains(t, msg, deniedWriter2573, "#2573 review round 2, N5: the permission, if they are there")
			} else {
				assert.NotContains(t, msg, "s3:GetObject", "objects missing: no permission gets past it")
			}
			var ke *ManifestKeyError
			assert.False(t, errors.As(err, &ke) && strings.Contains(ke.Error(), "wasn't seen"),
				"not a key to trust: %v", err)
		})
	}
	t.Run("a writer that seals nothing over plaintext versions", func(t *testing.T) {
		f, c := buildChain([]chainVersion{deletionOnly2515("d", ka), v1})
		gone(f)
		g := NewManifestStorageGuard(f, "b", "p", "d").Chain(c).WriterKeys([]string{ka.KMSKeyID})
		assert.NotErrorIs(t, g.CheckChain(context.Background()), ErrManifestUnchecked, "#1634: it builds no sealed version over them")
	})
}
