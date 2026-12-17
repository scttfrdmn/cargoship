package manifest

import (
	"context"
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
	// manifest is stored.
	claimRefused := func(id string) chainVersion {
		return chainVersion{id: id, manifest: at(sses3, written), data: ptr(at(sses3, written.Add(-time.Minute))),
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
		trust             bool // --trust-plaintext-manifest
		// reason is what CheckHead's refusal says; failed, when it refuses
		// nothing, the HEAD that failed it returns.
		reason string
		failed error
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
		{name: "a sealed HEAD over a version whose data is stored over",
			chain: []chainVersion{sealed("v3"), storedOver("v2"), plain("v1")}, gone: []string{"v1"},
			reason: storedOverReason, missing: []string{chunkOf("v1")}},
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
			reason: storedOverReason, missing: []string{chunkOf("v1")}},
		{name: "an older sealed version over a version refused by how its manifest is stored",
			chain: []chainVersion{sealed("v4"), sealed("v3"), claimRefused("v2"), plain("v1")}, gone: []string{"v1"},
			reason: claimRefusedReason, missing: []string{chunkOf("v1")}},
		{name: "a sealed HEAD over a version trusted on request whose manifest's HEAD S3 refuses",
			chain: []chainVersion{sealed("v3"), claimRefused("v2"), plain("v1")}, gone: []string{"v1"}, denied: "v2",
			trust: true, failed: forbidden, missing: []string{chunkOf("v1")}},
		// Where the walk stopped before, CheckHead stops too.
		{name: "a HEAD that failed, refusing nothing",
			chain: []chainVersion{plain("v2"), plain("v1")}, throttled: "v2", gone: []string{"v1"},
			failed: slowDown, unheaded: chunkOf("v1")},
		{name: "data under a KMS key below the refusal",
			chain: []chainVersion{claimRefused("v3"), plain("v2"), plain("v1")}, gone: []string{"v1"},
			reason: claimRefusedReason, unheaded: chunkOf("v1")},
		{name: "a HEAD below the refusal that failed",
			chain: []chainVersion{claimRefused("v3"), plain("v2"), plain("v1")}, throttled: "v2", gone: []string{"v1"},
			reason: claimRefusedReason, unheaded: chunkOf("v1")},
		{name: "an encrypted version below a sealed HEAD's refusal",
			chain: []chainVersion{sealed("v3"), claimRefused("v2"), sealed("v1")}, gone: []string{"v1"},
			reason: claimRefusedReason, unheaded: chunkOf("v1")},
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
			g := NewManifestStorageGuard(heads, "b", "p", tc.chain[0].id).Chain(chain).Trust(tc.trust)
			err := g.CheckHead(context.Background())

			require.Error(t, err)
			if tc.failed != nil {
				assert.ErrorIs(t, err, tc.failed)
			} else {
				assert.ErrorIs(t, err, ErrManifestDowngrade, "verify says the manifest is not trusted")
				assert.Contains(t, err.Error(), tc.reason)
			}
			assert.Equal(t, tc.missing, g.Missing(), "the object missing below the refusal is named")
			if tc.unheaded != "" {
				assert.NotContains(t, heads.keys, tc.unheaded, "no HEAD the walk didn't make before")
			}
		})
	}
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
