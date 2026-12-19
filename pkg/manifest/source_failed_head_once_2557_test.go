package manifest

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/aws/smithy-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestManifestStorageGuard_CheckHeadSaysEachFailedHEADOnce pins #2557. The
// guard keeps each version's own data as it found it (ownOf), so two walks
// that stop at the same version return the same failed HEAD, and plain
// verify printed it twice in its "not fully checked" block: CheckHead's join
// kept both copies, and the copy a version left unchecked for it
// (ManifestUncheckedError, #2541) says already.
//   - D1: a sealed version's walk leaves it unchecked for v1's throttled
//     HEAD, which the HEAD's own walk stopped at too.
//   - D2: the walk below the HEAD's refusal (sampleRest) and an older sealed
//     version's walk, refused at v2, both stop at v1.
func TestManifestStorageGuard_CheckHeadSaysEachFailedHEADOnce(t *testing.T) {
	k := ObjectEncryption{Algorithm: "aws:kms", KMSKeyID: "arn:aws:kms:us-west-2:111122223333:key/mine"}
	sses3 := ObjectEncryption{Algorithm: "AES256"}
	written := plaintextOverEncryptedSince.Add(time.Hour)
	at := func(e ObjectEncryption, when time.Time) storedObject { return storedObject{e, when} }
	ptr := func(o storedObject) *storedObject { return &o }
	plain := func(id string) chainVersion {
		return chainVersion{id: id, manifest: at(k, written), data: ptr(at(k, written.Add(-time.Minute))), claim: k.KMSKeyID}
	}
	// claimRefused records K, but its manifest and data are under SSE-S3:
	// refused by how its manifest is stored. #2590 review, B1: its data is
	// stored before keyedResumesSince, as a resume's may be (#1527), so below
	// a sealed version it is still refused as a downgrade, not left
	// unchecked for data outside KMS under a manifest that records a key
	// (#2582 review round 2, B2), which leaves no refusal beside the failure.
	claimRefused := func(id string) chainVersion {
		return chainVersion{id: id, manifest: at(sses3, written), data: ptr(at(sses3, keyedResumesSince.Add(-time.Hour))),
			claim: k.KMSKeyID}
	}
	// outside records no key, and it and its data are under SSE-S3.
	outside := func(id string) chainVersion {
		return chainVersion{id: id, manifest: at(sses3, written), data: ptr(at(sses3, written.Add(-time.Minute)))}
	}
	// sealedLost is sealed under K, its data missing.
	sealedLost := func(id string) chainVersion {
		return chainVersion{id: id, encrypted: true, manifest: at(k, written.Add(24*time.Hour)), foreign: []string{chunkOf(id)}}
	}
	slowDown := &smithy.GenericAPIError{Code: "SlowDown", Message: "Please reduce your request rate."}
	failedHEAD := "HEAD s3://b/" + chunkOf("v1") + ": "

	for _, tc := range []struct {
		name    string
		chain   []chainVersion
		trust   bool
		refused bool // a refusal is beside the failure
	}{
		{name: "D1: a sealed version left unchecked for the HEAD the HEAD's own walk stopped at",
			chain: []chainVersion{plain("v3"), sealedLost("v2"), plain("v1")}},
		{name: "D1, beside the HEAD's refusal",
			chain: []chainVersion{claimRefused("v3"), sealedLost("v2"), plain("v1")}, refused: true},
		{name: "D2: the walk below the HEAD's refusal and an older sealed version's walk",
			chain: []chainVersion{claimRefused("v4"), sealedLost("v3"), claimRefused("v2"), plain("v1")}, refused: true},
		{name: "D2, the HEAD's own walk and an older sealed version's walk",
			chain: []chainVersion{plain("v4"), sealedLost("v3"), claimRefused("v2"), plain("v1")}, refused: true},
		{name: "D1, below the HEAD's refusal trusted on request",
			chain: []chainVersion{claimRefused("v4"), sealedLost("v3"), outside("v2"), plain("v1")}, trust: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, c := buildChain(tc.chain)
			f.headErr = map[string]error{chunkOf("v1"): slowDown}
			err := NewManifestStorageGuard(f, "b", "p", tc.chain[0].id).Chain(c).Trust(tc.trust).
				CheckHead(context.Background())
			require.Error(t, err)
			assert.ErrorIs(t, err, slowDown)
			assert.Equal(t, tc.refused, errors.Is(err, ErrManifestDowngrade))
			assert.Equal(t, 1, strings.Count(err.Error(), failedHEAD), "v1's failed HEAD is said once:\n%v", err)
			if tc.refused {
				assert.True(t, failedApart(err, slowDown), "the failure is a part of its own, beside the refusal "+
					"(#2527 review, F1): %v", err)
			}
		})
	}
}

// structError2557 is an error of a comparable struct type whose field may
// hold a value of a type that isn't comparable.
type structError2557 struct{ v any }

func (e structError2557) Error() string { return "struct error" }

// TestDistinctParts_ComparesOnlyComparableValues pins #2590 review, n1:
// sameError compared two values of one comparable type with ==, which
// panics when an interface field of both holds a value of one type that
// isn't comparable. Such parts are kept, each, and nothing panics.
func TestDistinctParts_ComparesOnlyComparableValues(t *testing.T) {
	a, b := structError2557{v: []int{1}}, structError2557{v: []int{1}}
	require.NotPanics(t, func() { assert.False(t, sameError(a, b)) })
	require.NotPanics(t, func() { assert.Len(t, distinctParts([]error{a, b}), 2) })
	c := structError2557{v: 1}
	assert.True(t, sameError(c, structError2557{v: 1}), "a comparable value is compared")
	assert.Len(t, distinctParts([]error{c, c, nil}), 1)
	failed := errors.New("HEAD failed")
	ue := &ManifestUncheckedError{UploadID: "v1", Err: failed}
	assert.Equal(t, []error{ue, a}, distinctParts([]error{failed, ue, a, failed}),
		"the failure an unchecked part wraps goes, and the rest keeps its order")
}
