package manifest

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestManifestStorageGuard_AFailedManifestHEADOfAClaimIsTheVersions pins the
// #2404 review's round 6, I1. A read judges a version whose manifest records
// a KMS key, and whose data it found outside KMS (#1527), by how its manifest
// object is stored (claimVerdict). A HEAD of that object that failed gave a
// bare ErrManifestUnchecked, which the guard didn't record and no flag got
// past: verify --deep, which judges by Err, served every chunk and passed,
// a planted v1 too, and restore failed v2's files with no refusal, while
// --trust-plaintext-manifest, which its pre-flight suggested, didn't help. It
// is now judged as a failed HEAD of a manifest is when the read judges it
// against its data (judge): unchecked for a failure S3 or the network may not
// repeat, refused for any other, recorded once and cleared by the flag that
// clears a refusal of the version. Under an encrypted v2, a v1 trusted on
// request still shows nothing of v2's key, as when a HEAD of v1's data
// fails: v2 is left unchecked, or refused, for --trust-manifest-key.
func TestManifestStorageGuard_AFailedManifestHEADOfAClaimIsTheVersions(t *testing.T) {
	k1 := ObjectEncryption{Algorithm: "aws:kms", KMSKeyID: "arn:aws:kms:us-west-2:111122223333:key/one"}
	sses3 := ObjectEncryption{Algorithm: "AES256"}
	written := kmsManifestsSince.Add(time.Hour)
	later := written.Add(24 * time.Hour)
	at := func(e ObjectEncryption, when time.Time) storedObject { return storedObject{e, when} }
	// v1 records K1, and its one chunk is outside KMS, stored before its
	// manifest. Its manifest is stored under K1 (genuine), or outside KMS
	// (planted, refused when its HEAD answers).
	version1 := func(manifest ObjectEncryption) chainVersion {
		return chainVersion{id: "v1", manifest: at(manifest, later), data: &storedObject{sses3, written}, claim: k1.KMSKeyID}
	}
	heads := map[string]chainVersion{
		"plaintext": {id: "v2", manifest: at(k1, later), data: &storedObject{k1, written}, claim: k1.KMSKeyID},
		"encrypted": {id: "v2", encrypted: true, manifest: at(k1, later), data: &storedObject{k1, written}},
	}
	failures := map[string]error{
		"a 503": sdkHeadError(http.StatusServiceUnavailable, "ServiceUnavailable", "Service Unavailable"),
		"a 403": sdkHeadError(http.StatusForbidden, "Forbidden", "Forbidden"),
	}
	manifestKey := UploadKey("p", "v1", ManifestFileNameGZ)
	ctx := context.Background()

	keyed := []string{k1.KMSKeyID}
	for _, tc := range []struct {
		head, failure, flags string
		trust                bool     // --trust-plaintext-manifest
		keys                 []string // --trust-manifest-key
		left                 []string // what a read refuses, by refusedVersions
	}{
		{"plaintext", "a 503", "none", false, nil, []string{"unchecked v1"}},
		{"plaintext", "a 503", "--trust-plaintext-manifest", true, nil, nil},
		{"plaintext", "a 403", "none", false, nil, []string{"refused v1"}},
		{"plaintext", "a 403", "--trust-plaintext-manifest", true, nil, nil},
		{"encrypted", "a 503", "none", false, nil, []string{"unchecked v1"}},
		{"encrypted", "a 503", "--trust-plaintext-manifest", true, nil, []string{"unchecked v2"}},
		{"encrypted", "a 503", "--trust-manifest-key K1", false, keyed, []string{"unchecked v1"}},
		{"encrypted", "a 503", "both", true, keyed, nil},
		{"encrypted", "a 403", "none", false, nil, []string{"refused v1"}},
		{"encrypted", "a 403", "--trust-plaintext-manifest", true, nil, []string{"key v2"}},
		{"encrypted", "a 403", "--trust-manifest-key K1", false, keyed, []string{"refused v1"}},
		{"encrypted", "a 403", "both", true, keyed, nil},
	} {
		for _, planted := range []bool{false, true} {
			name := tc.head + " head, " + tc.failure + ", " + tc.flags
			v1 := version1(k1)
			if planted {
				name += ", a planted v1"
				v1 = version1(sses3)
			}
			t.Run(name, func(t *testing.T) {
				failure := failures[tc.failure]
				build := func() (*storageFakeS3, *ReadChain) {
					f, chain := buildChain([]chainVersion{heads[tc.head], v1})
					f.headErr = map[string]error{manifestKey: failure}
					return f, chain
				}
				guard := func() *ManifestStorageGuard {
					f, chain := build()
					return NewManifestStorageGuard(f, "b", "p", "v2").Chain(chain).Trust(tc.trust).TrustKeys(tc.keys)
				}
				read := func(g *ManifestStorageGuard, key string) error {
					_, err := g.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String("b"), Key: aws.String(key)})
					return err
				}

				// restore: reads fail through what isn't trusted, and the
				// restore is refused (Err), once for the version.
				g := guard().FailReads()
				err := read(g, chunkOf("v2"))
				_ = read(g, chunkOf("v1"))
				assert.ElementsMatch(t, tc.left, refusedVersions(g.Err()), "recorded, each once")
				if len(tc.left) == 0 {
					require.NoError(t, err, "trusted on request")
					require.NoError(t, read(g, chunkOf("v1")))
					assert.NotEmpty(t, g.Notes())
				} else {
					require.Error(t, err, "a read of v2's chunk, under K1, through the chain")
					assert.Equal(t, 1, strings.Count(err.Error(), failure.Error()), "names the HEAD once: %v", err)
					if strings.HasPrefix(tc.left[0], "unchecked") {
						assert.ErrorIs(t, err, ErrManifestUnchecked)
						assert.NotErrorIs(t, err, ErrManifestDowngrade, "nothing showed it isn't trusted")
					} else {
						assert.ErrorIs(t, err, ErrManifestDowngrade)
					}
				}

				// The pre-flight of an archived chunk under K1 judges it as
				// the read does, so its hint is for what Err holds.
				g = guard()
				pre := g.JudgeStored(ctx, chunkOf("v2"), k1, written)
				assert.Equal(t, len(tc.left) == 0, pre == nil, "the pre-flight: %v", pre)
				var unchecked *ManifestUncheckedError
				assert.Equal(t, len(tc.left) > 0 && strings.HasPrefix(tc.left[0], "unchecked"), errors.As(pre, &unchecked),
					"a check that couldn't run, not a refusal: %v", pre)

				// verify --deep: every chunk is served, and the guard's Err
				// fails it.
				g = guard()
				require.NoError(t, read(g, chunkOf("v2")))
				require.NoError(t, read(g, chunkOf("v1")))
				assert.ElementsMatch(t, tc.left, refusedVersions(g.Err()), "verify --deep fails on Err")

				if planted {
					// A planted v1 is refused exactly where it is refused
					// when its HEAD answers.
					f, chain := buildChain([]chainVersion{heads[tc.head], v1})
					answered := NewManifestStorageGuard(f, "b", "p", "v2").Chain(chain).Trust(tc.trust).TrustKeys(tc.keys)
					require.NoError(t, read(answered, chunkOf("v2")))
					require.NoError(t, read(answered, chunkOf("v1")))
					assert.Equal(t, answered.Err() != nil, len(tc.left) > 0,
						"refused where an answered HEAD refuses it: %v", answered.Err())
				}

				// sync: the writers' check. It skips an encrypted version
				// (#2363) and gives v1 as unchecked, in its own words: it
				// reads no data.
				writer := guard()
				err = writer.CheckChain(ctx)
				if tc.trust {
					require.NoError(t, err, "--trust-plaintext-manifest gets past v1, as on judge's path")
					// #2404 review round 7, nit 1: and notes it in the
					// writers' words, as it gives the error.
					assert.Contains(t, writer.Notes(), writerTrustedNote(failure),
						"a writer reads no data: %q", writer.Notes())
					return
				}
				require.Error(t, err, "sync must not build on v1")
				assert.ErrorIs(t, err, ErrManifestUnchecked)
				assert.NotErrorIs(t, err, ErrManifestDowngrade)
				assert.Contains(t, err.Error(), "couldn't check a plaintext manifest against how its data is stored: upload v1: ")
				assert.NotContains(t, err.Error(), "no data is read through the manifest")
				assert.Equal(t, 1, strings.Count(err.Error(), failure.Error()), "names the HEAD once: %v", err)
			})
		}
	}
}

// TestManifestStorageGuard_AFailedClaimHEADFromSeveralWalksIsGivenOnce pins
// forWriter's once (#2404 review round 6, nit 1). v3 and v2 name no data, so
// the walk of each, as v1's own, reaches v1, whose manifest records K1 and
// whose data is outside KMS, and judges it by how its manifest is stored. The
// HEAD of that object fails: a writer gives it once, in its own words, as a
// read records it once.
func TestManifestStorageGuard_AFailedClaimHEADFromSeveralWalksIsGivenOnce(t *testing.T) {
	k1 := ObjectEncryption{Algorithm: "aws:kms", KMSKeyID: "arn:aws:kms:us-west-2:111122223333:key/one"}
	sses3 := ObjectEncryption{Algorithm: "AES256"}
	written := kmsManifestsSince.Add(time.Hour)
	later := written.Add(24 * time.Hour)
	at := func(e ObjectEncryption, when time.Time) storedObject { return storedObject{e, when} }
	versions := []chainVersion{{id: "v3", manifest: at(sses3, later)}, {id: "v2", manifest: at(sses3, later)},
		{id: "v1", manifest: at(k1, later), data: &storedObject{sses3, written}, claim: k1.KMSKeyID}}
	ctx := context.Background()

	for name, failure := range map[string]error{
		"a 503": sdkHeadError(http.StatusServiceUnavailable, "ServiceUnavailable", "Service Unavailable"),
		"a 403": sdkHeadError(http.StatusForbidden, "Forbidden", "Forbidden"),
	} {
		t.Run(name, func(t *testing.T) {
			f, chain := buildChain(versions)
			f.headErr = map[string]error{UploadKey("p", "v1", ManifestFileNameGZ): failure}
			g := NewManifestStorageGuard(f, "b", "p", "v3").Chain(chain)
			err := g.CheckChain(ctx)
			require.Error(t, err)
			assert.ErrorIs(t, err, ErrManifestUnchecked)
			assert.Equal(t, 1, strings.Count(err.Error(), failure.Error()), "given once: %v", err)
			assert.Len(t, refusedVersions(g.Err()), 1, "recorded once")
		})
	}
}

// writerTrustedNote is a writer's note of v1, trusted on request, whose
// manifest's HEAD failed with failure (#2404 review round 7, nit 1).
func writerTrustedNote(failure error) string {
	return "trusted on request: " + ErrManifestUnchecked.Error() + ": upload v1: HEAD " +
		"s3://b/p/uploads/v1/manifest.json.gz: " + failure.Error()
}

// TestManifestStorageGuard_AWriterNotesAFailedManifestHEADInItsWords pins
// the #2404 review's round 7, nit 1: a writer that --trust-plaintext-manifest
// gets past a version whose manifest's HEAD failed noted it in a read's
// words, "the data it reads", and for a 403 "so it is not trusted", after
// "trusted on request". It reads no data: its note is in the words of its
// error, whether the version is judged by its data under KMS (judge) or by
// how its manifest is stored (judgeClaim).
func TestManifestStorageGuard_AWriterNotesAFailedManifestHEADInItsWords(t *testing.T) {
	k1 := ObjectEncryption{Algorithm: "aws:kms", KMSKeyID: "arn:aws:kms:us-west-2:111122223333:key/one"}
	sses3 := ObjectEncryption{Algorithm: "AES256"}
	written := kmsManifestsSince.Add(time.Hour)
	later := written.Add(24 * time.Hour)
	at := func(e ObjectEncryption, when time.Time) storedObject { return storedObject{e, when} }
	head := chainVersion{id: "v2", manifest: at(k1, later), data: &storedObject{k1, written}, claim: k1.KMSKeyID}
	ctx := context.Background()

	for _, data := range []ObjectEncryption{k1, sses3} {
		for name, failure := range map[string]error{
			"a 503": sdkHeadError(http.StatusServiceUnavailable, "ServiceUnavailable", "Service Unavailable"),
			"a 403": sdkHeadError(http.StatusForbidden, "Forbidden", "Forbidden"),
		} {
			t.Run(data.Algorithm+", "+name, func(t *testing.T) {
				f, chain := buildChain([]chainVersion{head,
					{id: "v1", manifest: at(k1, later), data: &storedObject{data, written}, claim: k1.KMSKeyID}})
				f.headErr = map[string]error{UploadKey("p", "v1", ManifestFileNameGZ): failure}
				g := NewManifestStorageGuard(f, "b", "p", "v2").Chain(chain).Trust(true)
				require.NoError(t, g.CheckChain(ctx))
				assert.Equal(t, []string{writerTrustedNote(failure)}, g.Notes())
			})
		}
	}
}

// TestManifestStorageGuard_CheckChainKeepsARefusalBesideAnUncheckedVersion
// pins the #2404 review's round 7, M1. v3, a compacted plaintext version,
// names v1's chunk and none of its own, and its manifest is stored under K2,
// not under K1, v1's data key: refused, against v1's chunk (checkForeign).
// The HEAD of v1's manifest fails, so v1 is unchecked. CheckChain gave the
// verdicts on v1's chunk as one error, and forWriter turned it into v1's
// unchecked alone: v3's refusal was lost, and sync said it couldn't check,
// not that v3 isn't trusted.
func TestManifestStorageGuard_CheckChainKeepsARefusalBesideAnUncheckedVersion(t *testing.T) {
	k1 := ObjectEncryption{Algorithm: "aws:kms", KMSKeyID: "arn:aws:kms:us-west-2:111122223333:key/one"}
	k2 := ObjectEncryption{Algorithm: "aws:kms", KMSKeyID: "arn:aws:kms:us-west-2:111122223333:key/two"}
	written := kmsManifestsSince.Add(time.Hour)
	later := written.Add(24 * time.Hour)
	at := func(e ObjectEncryption, when time.Time) storedObject { return storedObject{e, when} }
	f, chain := buildChain([]chainVersion{{id: "v3", manifest: at(k2, later), foreign: []string{chunkOf("v1")}},
		{id: "v2", manifest: at(k2, later), data: &storedObject{k2, written}},
		{id: "v1", manifest: at(k1, later), data: &storedObject{k1, written}}})
	failure := sdkHeadError(http.StatusServiceUnavailable, "ServiceUnavailable", "Service Unavailable")
	f.headErr = map[string]error{UploadKey("p", "v1", ManifestFileNameGZ): failure}
	g := NewManifestStorageGuard(f, "b", "p", "v3").Chain(chain)

	err := g.CheckChain(context.Background())
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrManifestDowngrade, "v3 isn't trusted: %v", err)
	assert.ErrorIs(t, err, ErrManifestUnchecked, "v1 wasn't checked: %v", err)
	assert.Contains(t, err.Error(), "upload v3's manifest reads data stored")
	assert.Contains(t, err.Error(), "couldn't check a plaintext manifest against how its data is stored: upload v1: ")
	assert.Equal(t, 1, strings.Count(err.Error(), failure.Error()), "v1's HEAD named once: %v", err)
}

// TestManifestStorageGuard_AClaimWhoseManifestIsntThereIsRefused pins the
// #2404 review's round 7, nit 2. A read judges v1, whose manifest records K1
// and whose data is outside KMS, by how its manifest is stored. The read was
// given no ManifestSource for v1, and no manifest object is at any of its
// names: that is a refusal, recorded, as judge records one, and cleared by
// --trust-plaintext-manifest with a note.
func TestManifestStorageGuard_AClaimWhoseManifestIsntThereIsRefused(t *testing.T) {
	k1 := ObjectEncryption{Algorithm: "aws:kms", KMSKeyID: "arn:aws:kms:us-west-2:111122223333:key/one"}
	sses3 := ObjectEncryption{Algorithm: "AES256"}
	written := kmsManifestsSince.Add(time.Hour)
	later := written.Add(24 * time.Hour)
	at := func(e ObjectEncryption, when time.Time) storedObject { return storedObject{e, when} }
	build := func() (*storageFakeS3, *ReadChain) {
		f, chain := buildChain([]chainVersion{
			{id: "v2", manifest: at(k1, later), data: &storedObject{k1, written}, claim: k1.KMSKeyID},
			{id: "v1", manifest: at(k1, later), data: &storedObject{sses3, written}, claim: k1.KMSKeyID}})
		delete(f.objects, UploadKey("p", "v1", ManifestFileNameGZ))
		chain.versions[chain.index["v1"]].src = ManifestSource{}
		return f, chain
	}
	read := func(g *ManifestStorageGuard) error {
		_, err := g.GetObject(context.Background(), &s3.GetObjectInput{Bucket: aws.String("b"), Key: aws.String(chunkOf("v2"))})
		return err
	}

	f, chain := build()
	g := NewManifestStorageGuard(f, "b", "p", "v2").Chain(chain).FailReads()
	err := read(g)
	require.Error(t, err, "a read through v1")
	assert.ErrorIs(t, err, ErrManifestDowngrade)
	assert.Equal(t, []string{"refused v1"}, refusedVersions(g.Err()))
	assert.Contains(t, err.Error(), "upload v1's plaintext manifest couldn't be checked against how the data it reads is "+
		"stored: no manifest object for it was found")

	f, chain = build()
	g = NewManifestStorageGuard(f, "b", "p", "v2").Chain(chain).FailReads().Trust(true)
	require.NoError(t, read(g), "--trust-plaintext-manifest gets past it")
	require.NoError(t, g.Err())
	assert.NotEmpty(t, g.Notes())
}
