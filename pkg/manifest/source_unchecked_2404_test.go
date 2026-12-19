package manifest

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// sdkHeadError is the SDK's error for a HEAD that S3 answers with status
// and no body, as the code it gives it.
func sdkHeadError(status int, code, message string) error {
	return &smithy.OperationError{ServiceID: "S3", OperationName: "HeadObject", Err: &awshttp.ResponseError{
		ResponseError: &smithyhttp.ResponseError{
			Response: &smithyhttp.Response{Response: &http.Response{StatusCode: status}},
			Err:      &smithy.GenericAPIError{Code: code, Message: message},
		},
	}}
}

// refusedVersions returns the versions err, a guard's Err, refuses, each as
// it is refused: "unchecked v1" for a ManifestUncheckedError, "refused v1"
// for an UnauthenticatedManifestError, "key v1" for a ManifestKeyError.
func refusedVersions(err error) []string {
	var out []string
	var walk func(error)
	walk = func(e error) {
		switch v := e.(type) {
		case nil:
		case *ManifestUncheckedError:
			out = append(out, "unchecked "+v.UploadID)
		case *UnauthenticatedManifestError:
			out = append(out, "refused "+v.UploadID)
		case *ManifestKeyError:
			out = append(out, "key "+v.UploadID)
		case interface{ Unwrap() []error }:
			for _, x := range v.Unwrap() {
				walk(x)
			}
		case interface{ Unwrap() error }:
			walk(v.Unwrap())
		}
	}
	walk(err)
	return out
}

// TestManifestStorageGuard_AnUncheckedVersionIsClearedByItsOwnFlag pins the
// #2404 review's round 5, nit 1: which flag clears a version left unchecked
// (ManifestUncheckedError) by a HEAD that S3 or the network may not fail
// again. It is the flag that clears a refusal of that version: the key an
// encrypted one is sealed under, --trust-plaintext-manifest for a plaintext
// one. So --trust-plaintext-manifest doesn't trust a key for this kind of
// error either. The chain is round 5's genuine one: v2, encrypted under K1,
// over a #1527-shaped plaintext v1 whose first chunk's HEAD gets a 503.
// #2541: v2 isn't cleared by its key since: it is judged by the key of v1's
// data (#2515), which the failure hid, and no flag can name a key that isn't
// shown. A retry that HEADs the data clears it.
func TestManifestStorageGuard_AnUncheckedVersionIsClearedByItsOwnFlag(t *testing.T) {
	k1 := ObjectEncryption{Algorithm: "aws:kms", KMSKeyID: "arn:aws:kms:us-west-2:111122223333:key/one"}
	sses3 := ObjectEncryption{Algorithm: "AES256"}
	written := kmsManifestsSince.Add(time.Hour)
	later := written.Add(24 * time.Hour)
	at := func(e ObjectEncryption, when time.Time) storedObject { return storedObject{e, when} }
	c1 := UploadKey("p", "v1", "shard-0/chunk-1.tar.zst")
	c2 := UploadKey("p", "v1", "shard-0/chunk-2.tar.zst")
	c3 := UploadKey("p", "v1", "shard-0/chunk-3.tar.zst")
	genuine := []chainVersion{{id: "v2", encrypted: true, manifest: at(k1, later)},
		{id: "v1", manifest: at(k1, later), data: &storedObject{sses3, written}, claim: k1.KMSKeyID,
			foreign: []string{c1, c2, c3},
			extra:   map[string]storedObject{c1: at(sses3, written), c2: at(k1, written), c3: at(k1, written)}}}
	unavailable := sdkHeadError(http.StatusServiceUnavailable, "ServiceUnavailable", "Service Unavailable")
	ctx := context.Background()

	for _, tc := range []struct {
		name  string
		trust bool     // --trust-plaintext-manifest
		keys  []string // --trust-manifest-key
		left  []string // what the read still refuses
		retry bool     // the HEAD doesn't fail
	}{
		{name: "no flag", left: []string{"unchecked v2", "unchecked v1"}},
		{name: "--trust-plaintext-manifest alone", trust: true, left: []string{"unchecked v2"}},
		// #2541: v2 is judged by the key of v1's data (#2515), which the 503
		// hid, and no flag can name a key that isn't shown: --trust-manifest-key
		// K1 got past it, and with it any key v1's data is under. A retry
		// that HEADs the data clears it.
		{name: "--trust-manifest-key K1 alone", keys: []string{k1.KMSKeyID}, left: []string{"unchecked v2", "unchecked v1"}},
		{name: "both", trust: true, keys: []string{k1.KMSKeyID}, left: []string{"unchecked v2"}},
		{name: "no flag, run again", retry: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, chain := buildChain(genuine)
			if !tc.retry {
				f.headErr = map[string]error{chunkOf("v1"): unavailable}
			}
			g := NewManifestStorageGuard(f, "b", "p", "v2").Chain(chain).FailReads().Trust(tc.trust).TrustKeys(tc.keys)
			_, err := g.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String("b"), Key: aws.String(c3)})
			assert.ElementsMatch(t, tc.left, refusedVersions(g.Err()))
			if len(tc.left) == 0 {
				require.NoError(t, err)
				assert.Empty(t, g.Notes())
				return
			}
			require.ErrorIs(t, err, ErrManifestUnchecked)
			assert.NotErrorIs(t, err, ErrManifestDowngrade)
		})
	}
}

// TestManifestStorageGuard_AManifestHEADThatMayNotFailAgainLeavesTheVersionUnchecked
// pins the #2404 review's round 5, nit 3. A read judges a plaintext version
// by how its manifest object is stored, and a HEAD of that object that
// failed was a refusal, as not trusted, for a 503 too: "not trusted", with
// the --trust-plaintext-manifest hint, for a failure a retry clears (round
// 4, nit a, for the data's HEADs). It is now unchecked, as for the data's.
// Any other failure, as a 403, is still a refusal. Either is the version's
// once, however many of its objects the read judges.
func TestManifestStorageGuard_AManifestHEADThatMayNotFailAgainLeavesTheVersionUnchecked(t *testing.T) {
	k1 := ObjectEncryption{Algorithm: "aws:kms", KMSKeyID: "arn:aws:kms:us-west-2:111122223333:key/one"}
	awsS3 := ObjectEncryption{Algorithm: "aws:kms", KMSKeyID: "arn:aws:kms:us-west-2:111122223333:key/aws-s3-managed"}
	written := kmsManifestsSince.Add(time.Hour)
	later := written.Add(24 * time.Hour)
	at := func(e ObjectEncryption, when time.Time) storedObject { return storedObject{e, when} }
	c1 := UploadKey("p", "v1", "shard-0/chunk-1.tar.zst")
	// v1 is plaintext, its manifest stored under K1, the key it records,
	// and its chunks under K1 and the AWS managed key: a read of both judges
	// its manifest against each way its data is stored.
	alone := []chainVersion{{id: "v1", manifest: at(k1, later), data: &storedObject{k1, written}, claim: k1.KMSKeyID,
		foreign: []string{c1}, extra: map[string]storedObject{c1: at(awsS3, written)}}}
	// under is v1 under v2, encrypted under K1. #2586: v1's data under two
	// keys below v2 is a change of key, which needs both trusted: that row
	// trusts them, so it judges the HEAD alone.
	under := append([]chainVersion{{id: "v2", encrypted: true, manifest: at(k1, later)}}, alone...)
	bothKeys := []string{k1.KMSKeyID, awsS3.KMSKeyID}
	unavailable := sdkHeadError(http.StatusServiceUnavailable, "ServiceUnavailable", "Service Unavailable")
	denied := sdkHeadError(http.StatusForbidden, "Forbidden", "Forbidden")
	manifestKey := UploadKey("p", "v1", ManifestFileNameGZ)
	ctx := context.Background()

	for _, tc := range []struct {
		name  string
		chain []chainVersion
		head  string
		err   error
		left  []string
		keys  []string // the keys trusted
	}{
		{name: "a 503, v1 alone", chain: alone, head: "v1", err: unavailable, left: []string{"unchecked v1"}},
		{name: "a 503, under an encrypted v2", chain: under, head: "v2", err: unavailable, left: []string{"unchecked v1"},
			keys: bothKeys},
		{name: "a 403, v1 alone", chain: alone, head: "v1", err: denied, left: []string{"refused v1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			build := func() (*storageFakeS3, *ReadChain) {
				f, chain := buildChain(tc.chain)
				f.headErr = map[string]error{manifestKey: tc.err}
				return f, chain
			}
			f, chain := build()
			g := NewManifestStorageGuard(f, "b", "p", tc.head).Chain(chain).FailReads().TrustKeys(tc.keys)
			var err error
			for _, key := range []string{chunkOf("v1"), c1} {
				_, err = g.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String("b"), Key: aws.String(key)})
				require.Error(t, err, "a read of %s through v1", key)
			}
			assert.Equal(t, tc.left, refusedVersions(g.Err()), "the version's, once")
			assert.Contains(t, err.Error(), tc.err.Error(), "the HEAD that failed")
			// #2404 review round 6, nit 2: once, though the read judged v1
			// as the chain, and as the manifest that decided the object.
			assert.Equal(t, 1, strings.Count(err.Error(), tc.err.Error()), "named once: %v", err)
			if tc.left[0] == "unchecked v1" {
				assert.ErrorIs(t, err, ErrManifestUnchecked)
				assert.ErrorIs(t, err, tc.err)
				assert.NotErrorIs(t, err, ErrManifestDowngrade, "nothing showed the manifest isn't trusted")
				assert.NotContains(t, err.Error(), "not trusted")
			} else {
				assert.ErrorIs(t, err, ErrManifestDowngrade)
			}

			f, chain = build()
			g = NewManifestStorageGuard(f, "b", "p", tc.head).Chain(chain).FailReads().Trust(true).TrustKeys(tc.keys)
			_, err = g.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String("b"), Key: aws.String(chunkOf("v1"))})
			require.NoError(t, err, "--trust-plaintext-manifest gets past it")
			require.NoError(t, g.Err())
			assert.NotEmpty(t, g.Notes())
		})
	}
}
