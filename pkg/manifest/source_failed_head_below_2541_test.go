package manifest

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// failedHEADs2541 are the ways a HEAD of data fails in #2541's tests: one S3
// or the network may not repeat, and one it repeats, as S3 answers a HEAD of
// an object stored with SSE-C, made without the customer key, with 400. With
// s3:PutObject alone, anyone can store such an object over a version's data.
var failedHEADs2541 = []struct {
	name string
	err  error
}{
	{"SlowDown", sdkHeadError(http.StatusServiceUnavailable, "SlowDown", "Please reduce your request rate.")},
	{"400, as for an object stored with SSE-C", sdkHeadError(http.StatusBadRequest, "BadRequest", "Bad Request")},
}

// TestManifestStorageGuard_AFailedHEADBelowASealedVersionIsntPassedByItsKey
// pins #2541 for reads. A version sealed over plaintext ones is judged by
// every key below it, down to an encrypted version (#2515), and a change of
// key is trusted only when both keys are (#2415). A data HEAD that failed
// ended that walk with a refusal of the version's own key alone, so
// --trust-manifest-key naming it got past the keys below:
//
//   - S1: the sealed version's own first data HEAD failed, so nothing below
//     was judged, and its link to a version under another key passed.
//   - S2: a plaintext version's data HEAD below it failed. The key that data
//     is under isn't shown, and no flag can name a key that wasn't shown, so
//     no trust flag gets past it now; a retry, or a full version, does.
//   - C: the data of a plaintext version below was stored over (#2397), which
//     #2404's refuseStoredOver refused under the sealed version's key alone:
//     the same hole, with s3:PutObject alone.
//   - D: a HEAD of the manifest of a version below, whose data is outside
//     KMS, failed: that hides no key, but ended the walk before the keys
//     below it too.
//
// The walk now goes on past each, and judges each key below.
func TestManifestStorageGuard_AFailedHEADBelowASealedVersionIsntPassedByItsKey(t *testing.T) {
	k1, k2 := sealedK1, sealedK2
	sses3 := ObjectEncryption{Algorithm: "AES256"}
	sealed := func(id string, k ObjectEncryption) chainVersion {
		return chainVersion{id: id, encrypted: true, manifest: sealedAt(k), data: sealedData(k)}
	}
	plain := func(id string, k ObjectEncryption) chainVersion {
		return chainVersion{id: id, manifest: sealedAt(k), data: sealedData(k), claim: k.KMSKeyID}
	}
	// storedOver is a plaintext version under k whose data was stored over
	// outside KMS since its manifest (#2397).
	storedOver := func(id string, k ObjectEncryption) chainVersion {
		v := plain(id, k)
		v.data = &storedObject{sses3, sealedNow.Add(time.Hour)}
		return v
	}
	// outside is a plaintext version that records k for its data, which is
	// outside KMS, stored before its manifest: it shows no key.
	outside := func(id string, k ObjectEncryption) chainVersion {
		v := plain(id, k)
		v.data = &storedObject{sses3, sealedNow.Add(-time.Hour)}
		return v
	}
	manifestOf := func(id string) string { return UploadKey("p", id, ManifestFileNameGZ) }
	both := []string{k1.KMSKeyID, k2.KMSKeyID}

	for _, tc := range []struct {
		name   string
		chain  []chainVersion
		failAt string   // the object whose HEAD fails; "" for none
		trust  bool     // --trust-plaintext-manifest
		keys   []string // --trust-manifest-key
		left   []string // what the read still refuses (refusedVersions)
		// named are the keys the refusal of the newest version names to
		// trust, as a change of key, each beside the other; below is the
		// version the newest is left unchecked by, a failure below that no
		// trust flag gets past; "" when there is none.
		named []string
		below string
	}{
		// S1.
		{name: "S1: its own data HEAD fails, over a version under another key",
			chain:  []chainVersion{sealed("v3", k2), plain("v2", k1), plain("v1", k1)},
			failAt: chunkOf("v3"), keys: []string{k2.KMSKeyID}, left: []string{"key v3"}, named: both},
		{name: "S1, both keys trusted", // the own HEAD is the version's, as it was
			chain:  []chainVersion{sealed("v3", k2), plain("v2", k1), plain("v1", k1)},
			failAt: chunkOf("v3"), keys: both},
		{name: "S1, over versions under its key", // a control: its own key, as before
			chain:  []chainVersion{sealed("v2", k2), plain("v1", k2)},
			failAt: chunkOf("v2"), keys: []string{k2.KMSKeyID}},
		// S2.
		{name: "S2: the data HEAD of the version it builds on fails",
			chain:  []chainVersion{sealed("v2", k2), plain("v1", k1)},
			failAt: chunkOf("v1"), trust: true, keys: []string{k2.KMSKeyID}, left: []string{"unchecked v2"}, below: "v1"},
		{name: "S2, both keys trusted",
			chain:  []chainVersion{sealed("v2", k2), plain("v1", k1)},
			failAt: chunkOf("v1"), trust: true, keys: both, left: []string{"unchecked v2"}, below: "v1"},
		{name: "S2, below data under its key", // #2515: the walk goes on below it
			chain:  []chainVersion{sealed("v3", k2), plain("v2", k2), plain("v1", k1)},
			failAt: chunkOf("v1"), trust: true, keys: []string{k2.KMSKeyID}, left: []string{"unchecked v3"}, below: "v1"},
		{name: "S2, above a version under another key",
			chain:  []chainVersion{sealed("v4", k2), plain("v3", k2), plain("v2", k1), plain("v1", k1)},
			failAt: chunkOf("v2"), trust: true, keys: []string{k2.KMSKeyID}, left: []string{"key v4", "unchecked v4"},
			named: both, below: "v2"},
		{name: "S2, above a version under another key, both keys trusted",
			chain:  []chainVersion{sealed("v4", k2), plain("v3", k2), plain("v2", k1), plain("v1", k1)},
			failAt: chunkOf("v2"), trust: true, keys: both, left: []string{"unchecked v4"}, below: "v2"},
		// C.
		{name: "C: the data of the version it builds on stored over",
			chain: []chainVersion{sealed("v2", k2), storedOver("v1", k1)},
			trust: true, keys: []string{k2.KMSKeyID}, left: []string{"unchecked v2"}, below: "v1"},
		{name: "C, above a version under another key",
			chain: []chainVersion{sealed("v3", k2), storedOver("v2", k1), plain("v1", k1)},
			trust: true, keys: []string{k2.KMSKeyID}, left: []string{"key v3", "unchecked v3"}, named: both, below: "v2"},
		{name: "C, above a version under another key, both keys trusted",
			chain: []chainVersion{sealed("v3", k2), storedOver("v2", k1), plain("v1", k1)},
			trust: true, keys: both, left: []string{"unchecked v3"}, below: "v2"},
		// D.
		{name: "D: a failed manifest HEAD of a version outside KMS, above one under another key",
			chain:  []chainVersion{sealed("v3", k2), outside("v2", k1), plain("v1", k1)},
			failAt: manifestOf("v2"), trust: true, keys: []string{k2.KMSKeyID}, left: []string{"key v3"}, named: both},
		{name: "D, both keys trusted", // it hides no key: the failure is the version's own, as it was
			chain:  []chainVersion{sealed("v3", k2), outside("v2", k1), plain("v1", k1)},
			failAt: manifestOf("v2"), trust: true, keys: both},
		// The ways past S2 and C: a retry that HEADs the data, and a full
		// version, which builds on none.
		{name: "S2 run again", chain: []chainVersion{sealed("v2", k2), plain("v1", k2)}},
		{name: "a full version over C", chain: []chainVersion{sealed("v3", k2)}},
	} {
		kinds := failedHEADs2541
		if tc.failAt == "" {
			kinds = kinds[:1] // no HEAD fails
		}
		for _, kind := range kinds {
			t.Run(tc.name+", "+kind.name, func(t *testing.T) {
				ctx := context.Background()
				head := tc.chain[0].id
				guard := func() *ManifestStorageGuard {
					f, c := buildChain(tc.chain)
					if tc.failAt != "" {
						f.headErr = map[string]error{tc.failAt: kind.err}
					}
					return NewManifestStorageGuard(f, "b", "p", head).Chain(c).Trust(tc.trust).TrustKeys(tc.keys)
				}
				g := guard().FailReads()
				_, err := g.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String("b"), Key: aws.String(chunkOf(head))})
				assert.ElementsMatch(t, tc.left, refusedVersions(g.Err()), "notes: %q", g.Notes())
				if len(tc.left) == 0 {
					require.NoError(t, err)
					return
				}
				require.Error(t, err)
				verify := guard().CheckHead(ctx)
				for _, r := range []struct {
					what string
					err  error
				}{{"restore", g.Err()}, {"verify", verify}} {
					var ke *ManifestKeyError
					if len(tc.named) > 0 {
						require.ErrorAs(t, r.err, &ke, r.what)
						assert.Equal(t, head, ke.UploadID, r.what)
						for _, k := range tc.named {
							assert.Contains(t, ke.Error(), "--trust-manifest-key "+k, r.what)
						}
					} else {
						assert.False(t, errors.As(r.err, &ke), "%s: no key refusal: %v", r.what, r.err)
					}
					var ue *ManifestUncheckedError
					if tc.below == "" {
						assert.False(t, errors.As(r.err, &ue) && ue.Below != "", "%s: %v", r.what, r.err)
						continue
					}
					require.ErrorAs(t, r.err, &ue, r.what)
					assert.Equal(t, head, ue.UploadID, r.what)
					assert.Equal(t, tc.below, ue.Below, r.what)
					// It advises no flag: none gets past it.
					assert.NotContains(t, ue.Error(), "--trust-", r.what)
					assert.Contains(t, ue.Error(), "upload "+tc.below, r.what)
					assert.NotErrorIs(t, ue, ErrManifestDowngrade, r.what)
				}
			})
		}
	}
}

// TestManifestStorageGuard_AWriterRefusesDataStoredOverBelowItsKey pins
// #2541 for writers. A writer judges the keys below a plaintext version the
// version sealed over it builds on, as a read does (#2515). Data stored over
// there (#2397) ended that walk, leaving the version's own check to refuse
// it, which --trust-plaintext-manifest gets past: the writer built on a
// chain whose keys below weren't judged. A data HEAD that fails there is
// refused by that own check whatever is trusted, as before. The walk now
// goes on below both, and data stored over is refused whatever is trusted:
// no flag can name the key that data was under.
func TestManifestStorageGuard_AWriterRefusesDataStoredOverBelowItsKey(t *testing.T) {
	k1, k2 := sealedK1, sealedK2
	sses3 := ObjectEncryption{Algorithm: "AES256"}
	sealed := chainVersion{id: "v3", encrypted: true, manifest: sealedAt(k2), data: sealedData(k2)}
	plain := func(id string, k ObjectEncryption) chainVersion {
		return chainVersion{id: id, manifest: sealedAt(k), data: sealedData(k), claim: k.KMSKeyID}
	}
	over := plain("v2", k1)
	over.data = &storedObject{sses3, sealedNow.Add(time.Hour)}
	for _, tc := range []struct {
		name    string
		chain   []chainVersion
		seals   bool     // the writer seals over a plaintext HEAD (WriterSeals)
		keys    []string // --trust-manifest-key
		refused []string // the keys refused, as a writer names them
		over    bool     // refused for data stored over
	}{
		{name: "a sealed HEAD over it", chain: []chainVersion{sealed, over}, over: true},
		{name: "a sealed HEAD over it, over a version under another key", chain: []chainVersion{sealed, over, plain("v1", k1)},
			refused: []string{k1.KMSKeyID}, over: true},
		{name: "the same, the other key trusted", chain: []chainVersion{sealed, over, plain("v1", k1)},
			keys: []string{k1.KMSKeyID}, over: true},
		{name: "a writer that seals over it", chain: []chainVersion{over, plain("v1", k2)}, seals: true, over: true},
		{name: "a full version", chain: []chainVersion{sealed}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, c := buildChain(tc.chain)
			g := NewManifestStorageGuard(f, "b", "p", tc.chain[0].id).Chain(c).Trust(true).TrustKeys(tc.keys).
				WriterKeys([]string{k2.KMSKeyID}).WriterSeals(tc.seals)
			err := g.CheckChain(context.Background())
			if len(tc.refused) == 0 && !tc.over {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Equal(t, tc.over, errors.Is(err, ErrDataStoredOver), "%v", err)
			if tc.over {
				assert.ErrorIs(t, err, ErrManifestUnchecked)
				assert.Contains(t, err.Error(), "upload v2")
			}
			for _, k := range tc.refused {
				assert.ErrorIs(t, err, ErrManifestKeyNotTrusted)
				assert.Contains(t, err.Error(), "is stored under KMS key "+k)
			}
		})
	}
}
