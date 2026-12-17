package manifest

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestManifestStorageGuard_CheckHeadJudgesTheKeyOfAHeadWhoseDataIsUnseen pins
// #2464. Plain verify (CheckHead) judges a plaintext HEAD over an encrypted
// version against the key that version's envelope is sealed under (keyOver,
// #2421 review), once its walk has seen the data it decides. When the HEAD's
// own data was all missing and nothing below it was under a KMS key, the walk
// left that data unseen, to be judged as it is read, and CheckHead reads none.
// So verify said only that an object was missing, or, with the older
// version's data found outside KMS, nothing about the manifest at all, while
// a restore, dvc, list and info refused the change of key. CheckHead now
// judges the HEAD's key when its own data is unseen, and reports the refusal,
// or its note, beside what is missing. #2491 review: so it does when a HEAD
// of its data fails otherwise, as a throttle (SlowDown) does, which ended the
// walk, and verify said only "not checked": the refusal is joined with the
// failure. A plaintext version over a plaintext one takes no HEAD of its
// manifest, as before.
func TestManifestStorageGuard_CheckHeadJudgesTheKeyOfAHeadWhoseDataIsUnseen(t *testing.T) {
	k := ObjectEncryption{Algorithm: "aws:kms", KMSKeyID: "arn:aws:kms:us-west-2:111122223333:key/mine"}
	other := ObjectEncryption{Algorithm: "aws:kms", KMSKeyID: "arn:aws:kms:us-west-2:111122223333:key/other"}
	sses3 := ObjectEncryption{Algorithm: "AES256"}
	now := plaintextOverEncryptedSince.Add(time.Hour)
	old := plaintextOverEncryptedSince.Add(-24 * time.Hour) // before v0.52.0, after v0.44.0
	at := func(e ObjectEncryption, when time.Time) storedObject { return storedObject{e, when} }
	data := func(e ObjectEncryption) *storedObject { o := at(e, old); return &o }
	// v2, as an upload --incremental --kms-key-id K stored it before
	// v0.52.0, recording K.
	head := func(d *storedObject) chainVersion {
		return chainVersion{id: "v2", manifest: at(k, old), data: d, claim: k.KMSKeyID}
	}
	sealed := func(e ObjectEncryption, d *storedObject) chainVersion {
		return chainVersion{id: "v1", encrypted: true, manifest: at(e, now), data: d}
	}
	// v1, a plaintext version, its data outside KMS.
	plain := chainVersion{id: "v1", manifest: at(sses3, old), data: data(sses3)}
	slowDown := &smithy.GenericAPIError{Code: "SlowDown", Message: "Please reduce your request rate."}

	for _, tc := range []struct {
		name string
		// v2 is the HEAD, its data under K unless set; gone is the version
		// whose data is removed, v2 unless set.
		v2, v1 chainVersion
		gone   string
		// throttled is true when the HEAD of v2's data fails with
		// SlowDown, which ends the walk, in place of the data removed.
		throttled bool
		trust     []ObjectEncryption
		// refused is true when the change of key is refused; noted, when
		// it is trusted, and noted.
		refused, noted bool
		// lost is true when CheckHead's error, with nothing refused, is
		// that the first object looked for is missing: no data at or
		// below the HEAD was found.
		lost bool
		// claimed is true when v2's data is found outside KMS: it records
		// K, so the walk judges it by how its manifest is stored (#2404
		// review item 4), which takes a HEAD of its manifest. When that
		// refuses it, the walk ends there, and CheckHead still HEADs v1's
		// data to name what is missing (#2404 review round 8, R1).
		claimed bool
	}{
		{name: "v1 sealed under another key, naming no data", v1: sealed(other, nil), refused: true},
		{name: "v1 sealed under another key, its data outside KMS", v1: sealed(other, data(sses3)), refused: true},
		{name: "the same, the HEAD's key trusted alone", v1: sealed(other, nil), trust: []ObjectEncryption{k},
			refused: true},
		{name: "the same, both keys trusted", v1: sealed(other, nil), trust: []ObjectEncryption{k, other},
			noted: true, lost: true},
		{name: "v1 sealed under the HEAD's key", v1: sealed(k, nil), lost: true},
		{name: "v1 sealed under the HEAD's key, its data outside KMS", v1: sealed(k, data(sses3))},
		// The HEAD's data found outside KMS, and v1's missing: the walk
		// left v1's data unseen, so CheckHead passed, saying nothing of
		// the key.
		{name: "v1's data missing, the HEAD's outside KMS", v2: head(data(sses3)), v1: sealed(other, data(k)),
			gone: "v1", refused: true, claimed: true},
		{name: "v1's data missing, the HEAD's outside KMS, both keys trusted", v2: head(data(sses3)),
			v1: sealed(other, data(k)), gone: "v1", trust: []ObjectEncryption{k, other}, noted: true, claimed: true},
		// The #2491 review, Nit 1: a HEAD of v2's data throttled.
		{name: "a HEAD of the HEAD's data throttled, v1 sealed under another key", v1: sealed(other, data(sses3)),
			throttled: true, refused: true},
		{name: "a HEAD of the HEAD's data throttled, both keys trusted", v1: sealed(other, data(sses3)),
			throttled: true, trust: []ObjectEncryption{k, other}, noted: true},
		{name: "a HEAD of the HEAD's data throttled, v1 sealed under the HEAD's key", v1: sealed(k, data(sses3)),
			throttled: true},
		// Nit 4: over a plaintext version there is no key to judge, so data
		// unseen takes no HEAD of a manifest, as before.
		{name: "v1 plaintext, its data outside KMS", v1: plain},
		{name: "v1 plaintext, its data missing, the HEAD's outside KMS", v2: head(data(sses3)), v1: plain, gone: "v1",
			claimed: true},
		// #2505: nor does a HEAD of the HEAD's data that failed; the
		// failure is returned, and nothing is refused.
		{name: "v1 plaintext, a HEAD of the HEAD's data throttled", v1: plain, throttled: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v2, gone := tc.v2, tc.gone
			if v2.id == "" {
				v2 = head(data(k))
			}
			if gone == "" {
				gone = "v2"
			}
			f, chain := buildChain([]chainVersion{v2, tc.v1})
			missing := []string{chunkOf(gone)}
			if tc.throttled {
				f.headErr, missing = map[string]error{chunkOf("v2"): slowDown}, nil
			} else {
				delete(f.objects, chunkOf(gone))
			}
			var trust []string
			for _, e := range tc.trust {
				trust = append(trust, e.KMSKeyID)
			}
			heads := &headKeys{storageFakeS3: f}
			g := NewManifestStorageGuard(heads, "b", "p", "v2").Chain(chain).TrustKeys(trust)
			err := g.CheckHead(context.Background())

			assert.Equal(t, missing, g.Missing(), "the object missing is named whatever the verdict")
			switch {
			case tc.claimed:
				assert.Contains(t, heads.keys, UploadKey("p", "v2", ManifestFileNameGZ), "v2 judged by how its manifest is stored")
			case !tc.v1.encrypted:
				assert.NotContains(t, heads.keys, UploadKey("p", "v2", ManifestFileNameGZ), "no key to judge, so no HEAD of the manifest")
			}
			if tc.throttled {
				assert.ErrorIs(t, err, slowDown, "the HEAD that failed is returned, whatever the verdict")
			}
			notes := strings.Join(g.Notes(), "\n")
			switch {
			case tc.refused:
				require.Error(t, err, "v2 is stored under another key than v1's envelope is sealed under")
				assert.ErrorIs(t, err, ErrManifestKeyNotTrusted)
				assert.ErrorIs(t, err, ErrManifestDowngrade, "verify says the manifest is not trusted")
				for _, s := range []string{"upload v1", "upload v2", k.KMSKeyID, other.KMSKeyID,
					"a change of key is trusted only when both keys are"} {
					assert.Contains(t, err.Error(), s)
				}
			case tc.lost:
				assert.ErrorIs(t, err, ErrDataObjectMissing)
				assert.NotErrorIs(t, err, ErrManifestDowngrade)
			case tc.throttled:
				assert.NotErrorIs(t, err, ErrManifestDowngrade)
			default:
				assert.NoError(t, err)
			}
			if !tc.noted {
				assert.NotContains(t, notes, "trusted on request")
				return
			}
			assert.Contains(t, notes, "trusted on request (--trust-manifest-key ")
			assert.Contains(t, notes, k.KMSKeyID)
			assert.Contains(t, notes, other.KMSKeyID, "the note names both keys")
		})
	}
}

// headKeys is a storageFakeS3 that records the key of each HEAD.
type headKeys struct {
	*storageFakeS3
	keys []string
}

func (h *headKeys) HeadObject(ctx context.Context, in *s3.HeadObjectInput, opts ...func(*s3.Options)) (*s3.HeadObjectOutput, error) {
	h.keys = append(h.keys, aws.ToString(in.Key))
	return h.storageFakeS3.HeadObject(ctx, in, opts...)
}
