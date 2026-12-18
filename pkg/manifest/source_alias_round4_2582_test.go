package manifest

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/aws/smithy-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// describeKeyFailed2582 is err as the SDK gives a kms:DescribeKey that
// failed before KMS answered it.
func describeKeyFailed2582(err error) error {
	return &smithy.OperationError{ServiceID: "KMS", OperationName: "DescribeKey", Err: err}
}

// repeatsText2582 is what the refusal of a version sealed over an alias
// that kms:DescribeKey failed to resolve for a reason a retry gets again
// says of running the command again.
const repeatsText2582 = "Running the command again fails the same way until"

// unresolvableWay2582 is the way out such a refusal gives, a reader's too
// (PR #2585 review round 2, R4-n1): the fault may be the recorded alias
// itself (an invalid ARN, a ValidationException, an answer that names no key
// ARN), which no fix of the reader's gets past.
const unresolvableWay2582 = "If no one can resolve the alias, write a full version, which builds on none " +
	fullVersionWays

// cancelledText2582 is what such a refusal says of a cancelled request
// (R4-n2), which running the command again doesn't repeat.
const cancelledText2582 = "The request was cancelled"

// TestManifestStorageGuard_AnAliasKMSFailsToResolveForAnyOtherReasonLeavesItUnchecked
// pins R3-N1 of PR #2582's security review, round 3, as the coordinator
// decided it: fail closed. Round 3 noted a recorded alias that
// kms:DescribeKey failed to resolve for any reason but a throttle, a 5xx or
// no answer, and judged the version as before, by its data's key alone: the
// E2 overwrite under an alias read with that note for a reader whose token
// had expired, whose answer named no key, or whose TLS failed. Only a
// reader that may not resolve the alias (kms:DescribeKey denied, the alias
// not found, no KMS client) notes it now. Any other failure leaves the
// version sealed over it unchecked, and a writer refuses it, as a throttle
// does, but its refusal says that running the command again fails the same
// way until what the failure names is fixed: it is no failure a retry may
// get past (AliasUnresolvedError.Passing).
func TestManifestStorageGuard_AnAliasKMSFailsToResolveForAnyOtherReasonLeavesItUnchecked(t *testing.T) {
	ka, kds := sealedK1, sealedK2
	v3 := chainVersion{id: "v3", encrypted: true, manifest: sealedAt(ka), data: sealedData(ka)}
	v1 := overwritten2575("v1", kds, ka)
	v1.claim = alias2582
	for _, fail := range []struct {
		name    string
		r       func() KeyDescriber
		err     error // the failure, when it is DescribeKey's
		note    bool  // noted, and judged as before
		passing bool  // a failure KMS or the network may not repeat
		// cancelled: the request was cancelled, which isn't the alias's
		// fault, nor one a retry gets again (PR #2585 review round 2,
		// R4-n2), though it is no failure KMS or the network may not repeat
		cancelled bool
	}{
		{name: "kms:DescribeKey denied", r: func() KeyDescriber { return &aliases2582{err: denied2582} }, note: true},
		{name: "the alias not found", r: func() KeyDescriber { return &aliases2582{} }, note: true},
		{name: "no KMS client", r: func() KeyDescriber { return nil }, note: true},
		{name: "a throttle", err: sdkHeadError(http.StatusBadRequest, "ThrottlingException", "Rate exceeded"),
			passing: true},
		{name: "an invalid ARN", err: sdkHeadError(http.StatusBadRequest, "InvalidArnException", "Invalid arn")},
		{name: "a name KMS rejects", err: sdkHeadError(http.StatusBadRequest, "ValidationException",
			"1 validation error detected: Value at 'keyId' failed to satisfy constraint")},
		{name: "an expired token", err: sdkHeadError(http.StatusBadRequest, "ExpiredTokenException",
			"The security token included in the request is expired")},
		{name: "an unrecognized client", err: sdkHeadError(http.StatusBadRequest, "UnrecognizedClientException",
			"The security token included in the request is invalid")},
		{name: "an invalid signature", err: sdkHeadError(http.StatusBadRequest, "InvalidSignatureException",
			"The request signature we calculated does not match")},
		{name: "a key in an invalid state", err: sdkHeadError(http.StatusBadRequest, "KMSInvalidStateException",
			"is pending deletion")},
		{name: "a 501", err: sdkHeadError(http.StatusNotImplemented, "", "Not Implemented")},
		{name: "a cancelled request", err: describeKeyFailed2582(context.Canceled), cancelled: true},
		{name: "a certificate no authority signed", err: describeKeyFailed2582(&url.Error{Op: "Post",
			URL: "https://kms.us-east-1.amazonaws.com/", Err: x509.UnknownAuthorityError{}})},
		{name: "a TLS alert", err: describeKeyFailed2582(&net.OpError{Op: "remote error",
			Err: errors.New("tls: handshake failure")})},
		{name: "credentials that couldn't be got", err: describeKeyFailed2582(fmt.Errorf("get identity: get "+
			"credentials: failed to refresh cached credentials: %w", errors.New("the SSO session has expired or is invalid")))},
		{name: "an answer that names no key", r: func() KeyDescriber {
			return &aliases2582{keys: map[string]string{alias2582: ""}}
		}},
	} {
		resolver := fail.r
		if resolver == nil {
			resolver = func() KeyDescriber { return &aliases2582{err: fail.err} }
		}
		for _, read := range []string{chunkOf("v3"), chunkOf("v1")} {
			t.Run(fail.name+", "+read, func(t *testing.T) {
				g, err := readAlias2582(t, []chainVersion{v3, v1}, read, resolver(), true, ka.KMSKeyID)
				notes := strings.Join(g.Notes(), "\n")
				if fail.note {
					require.NoError(t, err, "a reader that may not resolve the alias judges the version as before")
					assert.Contains(t, notes, "an alias this reader couldn't resolve")
					return
				}
				require.Error(t, err, "the key the alias names isn't shown")
				var ue *ManifestUncheckedError
				require.ErrorAs(t, g.Err(), &ue, "left unchecked, whatever is trusted: %v", err)
				assert.Equal(t, "v1", ue.Below)
				assert.ErrorIs(t, ue.Err, ErrAliasUnresolved)
				var ae *AliasUnresolvedError
				require.ErrorAs(t, ue.Err, &ae)
				assert.Equal(t, "v1", ae.UploadID)
				assert.Equal(t, alias2582, ae.Alias)
				assert.Equal(t, fail.passing, ae.Passing, "whether a retry may get past it")
				if fail.err != nil {
					assert.ErrorIs(t, ue.Err, fail.err)
				}
				msg := ue.Error()
				assert.Contains(t, msg, "upload v1's manifest records its data under "+alias2582+", and kms:DescribeKey "+
					"of it failed")
				switch {
				case fail.passing:
					assert.Contains(t, msg, "That is a failure KMS or the network may not repeat")
					assert.NotContains(t, msg, repeatsText2582)
				case fail.cancelled:
					assert.Contains(t, msg, cancelledText2582)
					assert.NotContains(t, msg, repeatsText2582, "R4-n2: a cancelled request isn't repeated")
					assert.NotContains(t, msg, unresolvableWay2582, "nor the alias's fault")
				default:
					assert.Contains(t, msg, repeatsText2582)
					assert.NotContains(t, msg, "may not repeat", "a retry gets it again")
					assert.Contains(t, msg, unresolvableWay2582, "R4-n1: a reader's way out, too")
				}
				assert.NotContains(t, notes, "couldn't resolve", "not read as before")
			})
		}
		if fail.note {
			continue
		}
		t.Run(fail.name+", a writer under Ka", func(t *testing.T) {
			f, c := buildChain([]chainVersion{v1})
			g := NewManifestStorageGuard(f, "b", "p", "v1").Chain(c).WriterKeys([]string{ka.KMSKeyID}).WriterSeals(true).
				AliasResolver(resolver())
			err := g.CheckChain(context.Background())
			require.Error(t, err, "a writer doesn't build on a version every read leaves unchecked")
			assert.ErrorIs(t, err, ErrManifestUnchecked)
			assert.ErrorIs(t, err, ErrAliasUnresolved)
			if fail.passing {
				assert.Contains(t, err.Error(), "That is a failure KMS or the network may not repeat")
				return
			}
			if fail.cancelled {
				assert.Contains(t, err.Error(), cancelledText2582)
				assert.NotContains(t, err.Error(), repeatsText2582)
				return
			}
			assert.Contains(t, err.Error(), repeatsText2582)
			assert.NotContains(t, err.Error(), "may not repeat")
			assert.Contains(t, err.Error(), unresolvableWay2582)
		})
	}
}

// TestManifestStorageGuard_DataUnderAnotherTrustedKeyUnderAnAliasKMSThrottledIsUnchecked
// pins R3-N2 of PR #2582's security review, round 3. Below a version sealed
// under Ka, v1's data is under Kds, another key, which is trusted, and its
// manifest records an alias. A throttled kms:DescribeKey of the alias leaves
// the key it names unshown there too, so the version sealed over it is
// unchecked (round 3, N2). No test reached that branch, so ignoring the
// failure there read it.
func TestManifestStorageGuard_DataUnderAnotherTrustedKeyUnderAnAliasKMSThrottledIsUnchecked(t *testing.T) {
	ka, kds := sealedK1, sealedK2
	v3 := chainVersion{id: "v3", encrypted: true, manifest: sealedAt(ka), data: sealedData(ka)}
	v1 := overwritten2575("v1", kds, kds)
	v1.claim = alias2582
	throttled := sdkHeadError(http.StatusBadRequest, "ThrottlingException", "Rate exceeded")
	for _, read := range []string{chunkOf("v3"), chunkOf("v1")} {
		t.Run("throttled, "+read, func(t *testing.T) {
			g, err := readAlias2582(t, []chainVersion{v3, v1}, read, &aliases2582{err: throttled}, false,
				ka.KMSKeyID, kds.KMSKeyID)
			require.Error(t, err, "the key the alias names isn't shown")
			var ue *ManifestUncheckedError
			require.ErrorAs(t, g.Err(), &ue, "%v", err)
			assert.Equal(t, "v1", ue.Below)
			assert.ErrorIs(t, ue.Err, ErrAliasUnresolved)
			assert.ErrorIs(t, ue.Err, throttled)
		})
		t.Run("resolved to the key its data is under, "+read, func(t *testing.T) {
			_, err := readAlias2582(t, []chainVersion{v3, v1}, read,
				&aliases2582{keys: map[string]string{alias2582: kds.KMSKeyID}}, false, ka.KMSKeyID, kds.KMSKeyID)
			require.NoError(t, err, "both keys are trusted, and the alias names Kds")
		})
	}
}
