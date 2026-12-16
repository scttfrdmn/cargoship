package manifest

import (
	"context"
	"strings"
	"testing"
	"time"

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
// or its note, beside what is missing.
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

	for _, tc := range []struct {
		name string
		// v2 is the HEAD, its data under K unless set; gone is the version
		// whose data is removed, v2 unless set.
		v2, v1 chainVersion
		gone   string
		trust  []ObjectEncryption
		// refused is true when the change of key is refused; noted, when
		// it is trusted, and noted.
		refused, noted bool
		// lost is true when CheckHead's error, with nothing refused, is
		// that the first object looked for is missing: no data at or
		// below the HEAD was found.
		lost bool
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
			gone: "v1", refused: true},
		{name: "v1's data missing, the HEAD's outside KMS, both keys trusted", v2: head(data(sses3)),
			v1: sealed(other, data(k)), gone: "v1", trust: []ObjectEncryption{k, other}, noted: true},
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
			delete(f.objects, chunkOf(gone))
			var trust []string
			for _, e := range tc.trust {
				trust = append(trust, e.KMSKeyID)
			}
			g := NewManifestStorageGuard(f, "b", "p", "v2").Chain(chain).TrustKeys(trust)
			err := g.CheckHead(context.Background())

			assert.Equal(t, []string{chunkOf(gone)}, g.Missing(), "the object missing is named whatever the verdict")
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
