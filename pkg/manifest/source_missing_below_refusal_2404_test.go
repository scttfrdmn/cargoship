package manifest

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/aws/smithy-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestManifestStorageGuard_CheckHeadNamesWhatIsMissingBelowARefusal pins
// #2404 review round 8, R1. A version's data found outside KMS shows no key,
// so plain verify's walk (CheckHead) went on below it, and named each older
// version's data object it found missing (#2133), which fails the run: a
// refusal is a warning, exit 0 (#1581). #2404 refuses such a version by how
// its manifest is stored (review item 4), or for its data stored over
// (#2397), and the walk ended there, so an older version's missing data went
// unnamed, and verify passed with a warning where it had failed. CheckHead
// now HEADs on below the refusal as the walk did, judging nothing, to name
// what is missing. It stops where the walk stopped: at data under a KMS key,
// at a HEAD that failed, and in a sealed version's walk at an encrypted
// version with a key.
func TestManifestStorageGuard_CheckHeadNamesWhatIsMissingBelowARefusal(t *testing.T) {
	k := ObjectEncryption{Algorithm: "aws:kms", KMSKeyID: "arn:aws:kms:us-west-2:111122223333:key/mine"}
	sses3 := ObjectEncryption{Algorithm: "AES256"}
	written := plaintextOverEncryptedSince.Add(time.Hour)
	later := written.Add(24 * time.Hour)
	at := func(e ObjectEncryption, when time.Time) storedObject { return storedObject{e, when} }
	ptr := func(o storedObject) *storedObject { return &o }
	// plain is a plaintext version as CargoShip stores one under K: its
	// data, then its manifest, under K, which it records.
	plain := func(id string) chainVersion {
		return chainVersion{id: id, manifest: at(k, written), data: ptr(at(k, written.Add(-time.Minute))), claim: k.KMSKeyID}
	}
	// claimRefused records K, but its manifest and its data are under
	// SSE-S3, its data stored before its manifest: refused by how its
	// manifest is stored. #2582 review round 2, B2: its data stored before
	// v0.52.0 (keyedResumesSince), as a resume then may have (#1527, #1624). Stored
	// since, it shows nothing below a sealed version, which is left
	// unchecked (TestManifestStorageGuard_DataOutsideKMSUnderARecordedKeyShowsNothing).
	claimRefused := func(id string) chainVersion {
		return chainVersion{id: id, manifest: at(sses3, written), data: ptr(at(sses3, keyedResumesSince.Add(-time.Hour))),
			claim: k.KMSKeyID}
	}
	// storedOver's manifest is under K, its data outside KMS and stored
	// after it: refused for its data stored over.
	storedOver := func(id string) chainVersion {
		return chainVersion{id: id, manifest: at(k, written), data: ptr(at(sses3, later)), claim: k.KMSKeyID}
	}
	sealed := func(id string) chainVersion {
		return chainVersion{id: id, encrypted: true, manifest: at(k, later), data: ptr(at(k, later))}
	}
	// #2404 review round 9, Nit B: unsealed is encrypted, but the read didn't
	// learn the key it is sealed under; outside is a plaintext version stored
	// outside KMS that records no key, as one written without --kms-key-id.
	unsealed := func(id string) chainVersion {
		v := sealed(id)
		v.unsealed = true
		return v
	}
	outside := func(id string) chainVersion {
		return chainVersion{id: id, manifest: at(sses3, written), data: ptr(at(sses3, written.Add(-time.Minute)))}
	}
	// Review round 9, N1: under another key, OTHER. pre44 is such a version
	// stored, data and manifest, before v0.44.0, its manifest under the
	// bucket's default encryption, as a release then stored it; underOther,
	// one CargoShip stores today under OTHER.
	other := ObjectEncryption{Algorithm: "aws:kms", KMSKeyID: "arn:aws:kms:us-west-2:111122223333:key/other"}
	before44 := kmsManifestsSince.Add(-24 * time.Hour)
	pre44 := func(id string) chainVersion {
		return chainVersion{id: id, manifest: at(sses3, before44), data: ptr(at(other, before44.Add(-time.Minute)))}
	}
	underOther := func(id string) chainVersion {
		return chainVersion{id: id, manifest: at(other, written), data: ptr(at(other, written.Add(-time.Minute))),
			claim: other.KMSKeyID}
	}
	// A refusal doesn't unwrap to its reason, which its message gives.
	const (
		claimRefusedReason = "records its data stored with SSE-KMS under " + "arn:aws:kms:us-west-2:111122223333:key/mine"
		storedOverReason   = "or stored over, since its manifest was written"
	)
	slowDown := &smithy.GenericAPIError{Code: "SlowDown", Message: "Please reduce your request rate."}
	forbidden := sdkHeadError(http.StatusForbidden, "Forbidden", "Forbidden")

	for _, tc := range []struct {
		name  string
		chain []chainVersion
		// gone are the versions whose chunk is removed; throttled, the one
		// whose chunk's HEAD fails with SlowDown; denied, the one whose
		// manifest's HEAD S3 refuses.
		gone              []string
		throttled, denied string
		trust             bool     // --trust-plaintext-manifest
		trustKeys         []string // --trust-manifest-key
		// reason is what CheckHead's refusal says; failed, the HEAD that
		// failed it returns, beside any refusal (#2527 review, F3).
		reason string
		failed error
		// below is, when CheckHead leaves the version unchecked for data below
		// whose key isn't shown, which no trust flag gets past (#2541), that
		// version; the reason is the failure's.
		below string
		// missing is what Missing names; unheaded, a chunk not HEADed, as
		// the walk didn't HEAD it before.
		missing  []string
		unheaded string
	}{
		{name: "a plaintext HEAD refused by how its manifest is stored",
			chain: []chainVersion{claimRefused("v2"), plain("v1")}, gone: []string{"v1"},
			reason: claimRefusedReason, missing: []string{chunkOf("v1")}},
		{name: "a plaintext HEAD whose data is stored over",
			chain: []chainVersion{storedOver("v2"), plain("v1")}, gone: []string{"v1"},
			reason: storedOverReason, missing: []string{chunkOf("v1")}},
		{name: "a sealed HEAD over a version refused by how its manifest is stored",
			chain: []chainVersion{sealed("v3"), claimRefused("v2"), plain("v1")}, gone: []string{"v1"},
			reason: claimRefusedReason, missing: []string{chunkOf("v1")}},
		// #2541: data stored over below a sealed version shows no key, and
		// the walk goes on below it, so it names what is missing there itself.
		{name: "a sealed HEAD over a version whose data is stored over",
			chain: []chainVersion{sealed("v3"), storedOver("v2"), plain("v1")}, gone: []string{"v1"},
			reason: storedOverReason, below: "v2", missing: []string{chunkOf("v1")}},
		{name: "a plaintext HEAD over a sealed version, below it data stored over",
			chain: []chainVersion{plain("v4"), sealed("v3"), storedOver("v2"), plain("v1")}, gone: []string{"v3", "v1"},
			reason: storedOverReason, missing: []string{chunkOf("v3"), chunkOf("v1")}},
		{name: "a version whose data is stored over below the refusal",
			chain: []chainVersion{claimRefused("v3"), storedOver("v2"), plain("v1")}, gone: []string{"v1"},
			reason: claimRefusedReason, missing: []string{chunkOf("v1")}},
		// The merge of #2493, which judges an older sealed version over a
		// plaintext one in CheckHead as the HEAD is (sealedOverPlaintextVerdict):
		// its walk below names what is missing too.
		{name: "an older sealed version over a version whose data is stored over",
			chain: []chainVersion{sealed("v4"), sealed("v3"), storedOver("v2"), plain("v1")}, gone: []string{"v1"},
			reason: storedOverReason, below: "v2", missing: []string{chunkOf("v1")}},
		{name: "an older sealed version over a version refused by how its manifest is stored",
			chain: []chainVersion{sealed("v4"), sealed("v3"), claimRefused("v2"), plain("v1")}, gone: []string{"v1"},
			reason: claimRefusedReason, missing: []string{chunkOf("v1")}},
		// #2569: v1, none of whose data is seen, leaves v3 unchecked
		// whatever is trusted, which stands for the HEAD that failed above
		// it, as #2541's does.
		{name: "a sealed HEAD over a version trusted on request whose manifest's HEAD S3 refuses",
			chain: []chainVersion{sealed("v3"), claimRefused("v2"), plain("v1")}, gone: []string{"v1"}, denied: "v2",
			trust: true, below: "v1", reason: "that data wasn't seen", missing: []string{chunkOf("v1")}},
		{name: "a sealed HEAD over a version trusted on request whose manifest's HEAD S3 refuses, v1 seen",
			chain: []chainVersion{sealed("v3"), claimRefused("v2"), plain("v1")}, denied: "v2", trust: true,
			failed: forbidden},
		// Review round 9, N1: a sealed version's walk went on past data
		// under another key that it only noted, stored before v0.44.0 with
		// its version's manifest, or trusted as a change of key (both keys
		// trusted).
		{name: "a sealed HEAD's refusal over data stored before v0.44.0 under another key",
			chain: []chainVersion{sealed("v4"), claimRefused("v3"), pre44("v2"), pre44("v1")}, gone: []string{"v1"},
			reason: claimRefusedReason, missing: []string{chunkOf("v1")}},
		{name: "a sealed HEAD's refusal over data under another key, the change trusted",
			chain: []chainVersion{sealed("v4"), claimRefused("v3"), underOther("v2"), underOther("v1")}, gone: []string{"v1"},
			trustKeys: []string{k.KMSKeyID, other.KMSKeyID}, reason: claimRefusedReason, missing: []string{chunkOf("v1")}},
		// Nit B: past data found outside KMS that nothing refuses, and, in a
		// sealed version's walk, past an encrypted version whose key the
		// read didn't learn, as the walk went on before.
		{name: "data outside KMS between the refusal and the loss",
			chain: []chainVersion{claimRefused("v3"), outside("v2"), plain("v1")}, gone: []string{"v1"},
			reason: claimRefusedReason, missing: []string{chunkOf("v1")}},
		{name: "data outside KMS between a sealed HEAD's refusal and the loss",
			chain: []chainVersion{sealed("v4"), claimRefused("v3"), outside("v2"), plain("v1")}, gone: []string{"v1"},
			reason: claimRefusedReason, missing: []string{chunkOf("v1")}},
		{name: "an encrypted version of no known key below a sealed HEAD's refusal",
			chain: []chainVersion{sealed("v4"), claimRefused("v3"), unsealed("v2"), plain("v1")}, gone: []string{"v2", "v1"},
			reason: claimRefusedReason, missing: []string{chunkOf("v2"), chunkOf("v1")}},
		// Where the walk stopped before, CheckHead stops too.
		{name: "a HEAD that failed, refusing nothing",
			chain: []chainVersion{plain("v2"), plain("v1")}, throttled: "v2", gone: []string{"v1"},
			failed: slowDown, unheaded: chunkOf("v1")},
		{name: "data under a KMS key below the refusal",
			chain: []chainVersion{claimRefused("v3"), plain("v2"), plain("v1")}, gone: []string{"v1"},
			reason: claimRefusedReason, unheaded: chunkOf("v1")},
		// #2527 review, F3: the HEAD below that failed is returned beside
		// the refusal, as the walk's lookup was before #2404, so verify
		// says the storage was not fully checked: v1's data, below it, went
		// unseen.
		{name: "a HEAD below the refusal that failed",
			chain: []chainVersion{claimRefused("v3"), plain("v2"), plain("v1")}, throttled: "v2", gone: []string{"v1"},
			reason: claimRefusedReason, failed: slowDown, unheaded: chunkOf("v1")},
		{name: "a HEAD that failed below data stored over",
			chain: []chainVersion{storedOver("v3"), plain("v2"), plain("v1")}, throttled: "v2", gone: []string{"v1"},
			reason: storedOverReason, failed: slowDown, unheaded: chunkOf("v1")},
		{name: "a HEAD that failed below a sealed HEAD's refusal",
			chain: []chainVersion{sealed("v4"), claimRefused("v3"), outside("v2"), plain("v1")}, throttled: "v2",
			gone: []string{"v1"}, reason: claimRefusedReason, failed: slowDown, unheaded: chunkOf("v1")},
		// #2541: v3's walk goes on past v2's data stored over, which leaves
		// v3 unchecked whatever is trusted, naming v2, and the HEAD below
		// that failed is a part of its own beside it.
		{name: "a HEAD that failed below an older sealed version's refusal",
			chain: []chainVersion{sealed("v4"), sealed("v3"), storedOver("v2"), plain("v1")}, throttled: "v1",
			below: "v2", reason: storedOverReason, failed: slowDown},
		// #2559 review round 3, N1: #2527's row above, with v3 refused by how
		// v2's manifest is stored, which ends its walk: the HEAD below that
		// failed is sampleRest's (sealedOverPlaintextVerdict), a part of its
		// own beside the refusal.
		{name: "a HEAD that failed below an older sealed version's refusal by how a manifest is stored",
			chain: []chainVersion{sealed("v4"), sealed("v3"), claimRefused("v2"), plain("v1")}, throttled: "v1",
			reason: claimRefusedReason, failed: slowDown},
		{name: "a HEAD that failed below data stored over, trusted on request",
			chain: []chainVersion{storedOver("v3"), outside("v2"), plain("v1")}, throttled: "v2", gone: []string{"v1"},
			trust: true, failed: slowDown, unheaded: chunkOf("v1")},
		{name: "an encrypted version below a sealed HEAD's refusal",
			chain: []chainVersion{sealed("v3"), claimRefused("v2"), sealed("v1")}, gone: []string{"v1"},
			reason: claimRefusedReason, unheaded: chunkOf("v1")},
		// Review round 9, N1: and where a sealed version's walk refused data
		// under another key, or accepted data under its own.
		{name: "data under a sealed HEAD's own key below its refusal",
			chain: []chainVersion{sealed("v4"), claimRefused("v3"), plain("v2"), plain("v1")}, gone: []string{"v1"},
			reason: claimRefusedReason, unheaded: chunkOf("v1")},
		{name: "data stored before v0.44.0 under a sealed HEAD's own key below its refusal",
			chain: []chainVersion{sealed("v4"), claimRefused("v3"),
				{id: "v2", manifest: at(sses3, before44), data: ptr(at(k, before44.Add(-time.Minute)))}, pre44("v1")},
			gone: []string{"v1"}, reason: claimRefusedReason, unheaded: chunkOf("v1")},
		{name: "data under another key below a sealed HEAD's refusal, only that key trusted",
			chain: []chainVersion{sealed("v4"), claimRefused("v3"), underOther("v2"), underOther("v1")}, gone: []string{"v1"},
			trustKeys: []string{other.KMSKeyID}, reason: claimRefusedReason, unheaded: chunkOf("v1")},
		// #2404 review round 10, Nit C: a change of key is trusted only when
		// both keys are, so the sealed key alone goes on past nothing.
		{name: "data under another key below a sealed HEAD's refusal, only the sealed key trusted",
			chain: []chainVersion{sealed("v4"), claimRefused("v3"), underOther("v2"), underOther("v1")}, gone: []string{"v1"},
			trustKeys: []string{k.KMSKeyID}, reason: claimRefusedReason, unheaded: chunkOf("v1")},
		{name: "data stored before v0.44.0 under another key whose version's manifest wasn't",
			chain: []chainVersion{sealed("v4"), claimRefused("v3"),
				{id: "v2", manifest: at(sses3, written), data: ptr(at(other, before44))}, pre44("v1")},
			gone: []string{"v1"}, reason: claimRefusedReason, unheaded: chunkOf("v1")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, chain := buildChain(tc.chain)
			for _, id := range tc.gone {
				delete(f.objects, chunkOf(id))
			}
			f.headErr = map[string]error{}
			if tc.throttled != "" {
				f.headErr[chunkOf(tc.throttled)] = slowDown
			}
			if tc.denied != "" {
				f.headErr[UploadKey("p", tc.denied, ManifestFileNameGZ)] = forbidden
			}
			heads := &headKeys{storageFakeS3: f}
			g := NewManifestStorageGuard(heads, "b", "p", tc.chain[0].id).Chain(chain).Trust(tc.trust).TrustKeys(tc.trustKeys)
			err := g.CheckHead(context.Background())

			require.Error(t, err)
			var ue *ManifestUncheckedError
			switch {
			case tc.below != "":
				// #2541: under a sealed version, left unchecked whatever is
				// trusted, naming the version whose data's key wasn't shown.
				require.ErrorAs(t, err, &ue)
				assert.Equal(t, tc.below, ue.Below)
				assert.Contains(t, ue.Error(), tc.reason)
			case tc.reason != "":
				assert.ErrorIs(t, err, ErrManifestDowngrade, "verify says the manifest is not trusted")
				assert.Contains(t, err.Error(), tc.reason)
			}
			if tc.failed != nil {
				assert.ErrorIs(t, err, tc.failed)
				assert.True(t, failedApart(err, tc.failed), "the failed HEAD is a part of its own, beside any "+
					"refusal, for verify to print on its line (#2527 review, F1): %v", err)
			}
			assert.Equal(t, tc.missing, g.Missing(), "the object missing below the refusal is named")
			if tc.unheaded != "" {
				assert.NotContains(t, heads.keys, tc.unheaded, "no HEAD the walk didn't make before")
			}
		})
	}
}

// failedApart reports whether failed is err, or a part of err's join that
// holds no refusal, as verify splits CheckHead's error (storageRefusal).
func failedApart(err, failed error) bool {
	j, ok := err.(interface{ Unwrap() []error })
	if !ok {
		return errors.Is(err, failed) && !errors.Is(err, ErrManifestDowngrade)
	}
	for _, p := range j.Unwrap() {
		if errors.Is(p, failed) && !errors.Is(p, ErrManifestDowngrade) {
			return true
		}
	}
	return false
}

// TestManifestStorageGuard_CheckChainJudgesTheClaimOfAVersionWhoseForeignDataPasses
// pins #2404 review round 8, nit A. A writer's check (CheckChain) judges a
// plaintext version that names another version's object by that object
// (checkForeign), and one whose own data it didn't see by the key its
// manifest records (judgeClaim). An object it names that passes leaves its
// own data unseen, so the claim is still judged: here v2's manifest is
// stored under the object's key, which isn't the key v1, the encrypted
// version it builds on, records, and that is refused. Only checkForeign's
// dropping of verdicts that refused nothing kept it so.
func TestManifestStorageGuard_CheckChainJudgesTheClaimOfAVersionWhoseForeignDataPasses(t *testing.T) {
	k1 := ObjectEncryption{Algorithm: "aws:kms", KMSKeyID: "arn:aws:kms:us-west-2:111122223333:key/one"}
	k2 := ObjectEncryption{Algorithm: "aws:kms", KMSKeyID: "arn:aws:kms:us-west-2:111122223333:key/two"}
	written := plaintextOverEncryptedSince.Add(time.Hour)
	at := func(e ObjectEncryption, when time.Time) storedObject { return storedObject{e, when} }
	ptr := func(o storedObject) *storedObject { return &o }
	named := UploadKey("p", "v1", "shard-0/chunk-9.tar.zst")
	f, chain := buildChain([]chainVersion{
		{id: "v2", manifest: at(k1, written), data: ptr(at(k1, written)), foreign: []string{named}, claim: k1.KMSKeyID},
		{id: "v1", encrypted: true, manifest: at(k1, written), data: ptr(at(k1, written)), claim: k2.KMSKeyID,
			extra: map[string]storedObject{named: at(k1, written)}},
	})
	delete(f.objects, chunkOf("v2"))
	delete(f.objects, chunkOf("v1"))
	g := NewManifestStorageGuard(f, "b", "p", "v2").Chain(chain)

	err := g.CheckChain(context.Background())
	require.Error(t, err, "v2's manifest is stored under another key than v1 records")
	assert.ErrorIs(t, err, ErrManifestDowngrade)
	assert.Contains(t, err.Error(), "upload v2")
}
