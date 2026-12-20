package manifest

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"syscall"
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

// TestManifestStorageGuard_DataStoredOverSinceItsManifestShowsNoKey pins
// #2397. The guard took an older version's key from the first of its data
// objects it found, and one found outside KMS showed no key, so the walk went
// on without it. Someone who may write to the bucket stored junk over v1's
// first chunk outside KMS (SSE-S3), and planted v2 over v1, plaintext or
// sealed under a key of their own, tombstoning that chunk's files and any
// others. Nothing then showed v1's key, so v2 was accepted, and a restore of
// the rest of v1's files, each judged only against v1, exited 0 with files
// missing. Genuine data is stored before its manifest, so an object outside
// KMS that S3 dates after its version's manifest was stored over since. It
// now shows nothing: the guard samples the version's next object. When every
// one found was stored over, and a KMS key is the version's, nothing shows
// how its data is stored, which a read refuses. A dataset outside KMS copied
// to another bucket, its data after its manifests, reads as before.
func TestManifestStorageGuard_DataStoredOverSinceItsManifestShowsNoKey(t *testing.T) {
	k1 := ObjectEncryption{Algorithm: "aws:kms", KMSKeyID: "arn:aws:kms:us-west-2:111122223333:key/one"}
	k2 := ObjectEncryption{Algorithm: "aws:kms", KMSKeyID: "arn:aws:kms:us-west-2:111122223333:key/two"}
	sses3 := ObjectEncryption{Algorithm: "AES256"}
	// awsS3 is the AWS managed aws/s3 key, which anyone who may write to the
	// bucket may store an object under.
	awsS3 := ObjectEncryption{Algorithm: "aws:kms", KMSKeyID: "arn:aws:kms:us-west-2:111122223333:key/aws-s3-managed"}
	written := kmsManifestsSince.Add(time.Hour)
	later := written.Add(24 * time.Hour)
	at := func(e ObjectEncryption, when time.Time) storedObject { return storedObject{e, when} }
	ptr := func(o storedObject) *storedObject { return &o }
	c1 := UploadKey("p", "v1", "shard-0/chunk-1.tar.zst")
	c2 := UploadKey("p", "v1", "shard-0/chunk-2.tar.zst")
	c3 := UploadKey("p", "v1", "shard-0/chunk-3.tar.zst")
	// v1 is a plaintext version with four chunks: chunkOf("v1"), c1 and c2,
	// stored as given, which the guard samples (ownSamples), and c3, which a
	// restore reads: stored as c2 is, or when c2 is stored over, as the
	// genuine version stored it, under K1 when its manifest is stored under a
	// KMS key.
	v1 := func(c0, c12 storedObject, manifest storedObject) chainVersion {
		c3o := c12
		if c12.written.After(manifest.written) {
			c3o = at(manifest.enc, manifest.written)
			if manifest.enc.KMS() {
				c3o.enc = k1
			}
		}
		return chainVersion{id: "v1", manifest: manifest, data: ptr(c0), foreign: []string{c1, c2, c3},
			extra: map[string]storedObject{c1: c12, c2: c12, c3: c3o}}
	}
	plantedPlain := chainVersion{id: "v2", manifest: at(sses3, later)}
	plantedSealed := chainVersion{id: "v2", encrypted: true, manifest: at(k2, later)}

	for _, tc := range []struct {
		name  string
		chain []chainVersion
		// undated: the read didn't record when the manifests were stored, so
		// the guard HEADs them for it.
		undated bool
		// refused is the version a read refuses; "" when none is. storedOver
		// means nothing showed how the data is stored: CheckHead returns
		// that, and sync's check refuses it.
		refused    string
		storedOver bool
		// overNamed is what the stored-over refusal names: by default v1's
		// first chunk, and its two other samples.
		overNamed string
		// keyRefused: the refusal is of the HEAD's key, which
		// --trust-plaintext-manifest doesn't get past (#2404 review 2).
		keyRefused bool
		// claimRefused: v1's manifest is refused (judgeClaim), under an
		// encrypted HEAD, and --trust-plaintext-manifest leaves the HEAD's
		// key refused, which nothing then shows.
		claimRefused bool
		wantHeads    int // CheckHead's HEAD requests, when nothing is refused
	}{
		{name: "a plaintext HEAD over a version whose first chunk was stored over outside KMS",
			chain:   []chainVersion{plantedPlain, v1(at(sses3, later), at(k1, written), at(k1, written))},
			refused: "v2"},
		{name: "the same, the manifests undated",
			chain:   []chainVersion{plantedPlain, v1(at(sses3, later), at(k1, written), at(k1, written))},
			undated: true, refused: "v2"},
		{name: "an encrypted HEAD over it",
			chain:   []chainVersion{plantedSealed, v1(at(sses3, later), at(k1, written), at(k1, written))},
			refused: "v2"},
		{name: "every chunk found stored over",
			chain:   []chainVersion{plantedPlain, v1(at(sses3, later), at(sses3, later), at(k1, written))},
			refused: "v2", storedOver: true},
		{name: "every chunk found stored over, under an encrypted HEAD",
			chain:   []chainVersion{plantedSealed, v1(at(sses3, later), at(sses3, later), at(k1, written))},
			refused: "v2", storedOver: true},
		// #2404 review 3, item 1: a #1527-shaped v1, its first chunk outside
		// KMS and stored before its manifest, as a resume before v0.51.0 that
		// added --kms-key-id stored it, and junk over its other samples. The
		// search went on past the first chunk, found the others stored over,
		// and took the first as found: nothing showed v1's key, so a planted
		// HEAD was accepted, and a restore of v1's other files exited 0.
		{name: "junk over the chunks after one outside KMS stored before its manifest, under an encrypted HEAD",
			chain: []chainVersion{plantedSealed, func() chainVersion {
				v := v1(at(sses3, written.Add(-time.Hour)), at(sses3, later), at(k1, written))
				v.claim = k1.KMSKeyID
				return v
			}()},
			refused: "v2", storedOver: true, overNamed: c1 + " (and 1 more of its data objects)"},
		{name: "the same, under a plaintext HEAD",
			chain: []chainVersion{plantedPlain, func() chainVersion {
				v := v1(at(sses3, written.Add(-time.Hour)), at(sses3, later), at(k1, written))
				v.claim = k1.KMSKeyID
				return v
			}()},
			refused: "v2", storedOver: true, overNamed: c1 + " (and 1 more of its data objects)"},
		{name: "every chunk found stored over, of a version that records its key",
			chain: []chainVersion{plantedPlain, func() chainVersion {
				v := v1(at(sses3, later), at(sses3, later), at(sses3, written))
				v.claim, v.extra[c3] = k1.KMSKeyID, at(k1, written)
				return v
			}()},
			refused: "v2", storedOver: true},
		// #2404 review item 4: the junk dated before v1's manifest again, by
		// storing v1's manifest over too, outside KMS. Only a read of v1's
		// data under K1 refused it. #2404 review 2: v1's next object, under
		// K1, is looked at now, which refuses v2's manifest outside KMS.
		{name: "v1's manifest stored again outside KMS, after junk over its first chunk",
			chain: []chainVersion{plantedPlain, func() chainVersion {
				v := v1(at(sses3, later), at(k1, written), at(sses3, later.Add(time.Hour)))
				v.claim = k1.KMSKeyID
				return v
			}()},
			refused: "v2"},
		// With junk over every object sampled, v1's manifest, which records
		// K1 and is stored outside KMS since v0.44.0, is what judgeClaim
		// refuses.
		{name: "the same, junk over every object sampled",
			chain: []chainVersion{plantedPlain, func() chainVersion {
				v := v1(at(sses3, later), at(sses3, later), at(sses3, later.Add(time.Hour)))
				v.claim, v.extra[c3] = k1.KMSKeyID, at(k1, written)
				return v
			}()},
			refused: "v1"},
		// #2404 review 2, item 1: the same under a planted encrypted HEAD.
		// The refusal was v1's, of its plaintext manifest, so
		// --trust-plaintext-manifest accepted the planted v2, and two more
		// ways needed no flag: v1's manifest stored again under the AWS
		// managed key, or without the key it records. The search stopped at
		// v1's first object, found outside KMS, so its other objects, under
		// K1, were never looked at. They are now, and refuse v2's key.
		{name: "under an encrypted HEAD, v1's manifest stored again outside KMS, after junk over its first chunk",
			chain: []chainVersion{plantedSealed, func() chainVersion {
				v := v1(at(sses3, later), at(k1, written), at(sses3, later.Add(time.Hour)))
				v.claim = k1.KMSKeyID
				return v
			}()},
			refused: "v2", keyRefused: true},
		{name: "the same, v1's manifest stored again under the AWS managed key",
			chain: []chainVersion{plantedSealed, func() chainVersion {
				v := v1(at(sses3, later), at(k1, written), at(awsS3, later.Add(time.Hour)))
				v.claim = k1.KMSKeyID
				return v
			}()},
			refused: "v2", keyRefused: true},
		{name: "the same, v1's manifest stored again without the key it records",
			chain:   []chainVersion{plantedSealed, v1(at(sses3, later), at(k1, written), at(sses3, later.Add(time.Hour)))},
			refused: "v2", keyRefused: true},
		// And with junk over every object the guard samples, nothing of v1
		// is under K1 but what a restore reads. v1's manifest, stored again
		// outside KMS while it records K1, is refused (judgeClaim). Trusted
		// with --trust-plaintext-manifest, v2's key, which nothing shows, is
		// refused: that flag trusts no key.
		{name: "the same, junk over every object sampled",
			chain: []chainVersion{plantedSealed, func() chainVersion {
				v := v1(at(sses3, later), at(sses3, later), at(sses3, later.Add(time.Hour)))
				v.claim, v.extra[c3] = k1.KMSKeyID, at(k1, written)
				return v
			}()},
			refused: "v1", claimRefused: true},
		// #2404 review item 3: S3 dates an object completed from a multipart
		// upload by when the upload was started. Junk completed from one
		// started before v1's manifest was written is dated before it, as
		// genuine data is, and manifests record no ETag of their data to
		// tell it by. So the planted v2 is accepted, and a restore of v1's
		// other files exits 0 with the tombstoned ones missing. This pins
		// the gap security.md documents; verify --deep of v1 finds the junk
		// by its chunk's SHA-256.
		{name: "junk from a multipart upload started before v1's manifest, undetected",
			chain:     []chainVersion{plantedPlain, v1(at(sses3, written.Add(-time.Minute)), at(k1, written), at(k1, written))},
			wantHeads: 1},
		// #2404 review 2: unless v1 records its key, as every --kms-key-id
		// manifest since v0.44.0 does: its other samples are looked at, so
		// the junk must be over each of them.
		{name: "the same, of a version that records its key",
			chain: []chainVersion{plantedPlain, func() chainVersion {
				v := v1(at(sses3, written.Add(-time.Minute)), at(k1, written), at(k1, written))
				v.claim = k1.KMSKeyID
				return v
			}()},
			refused: "v2"},
		// Genuine data outside KMS: stored before its manifest, as a resume
		// before v0.51.0 that added --kms-key-id stored what it uploaded
		// first (#1527); and a version compacted since, whose manifest was
		// rewritten.
		{name: "a chunk outside KMS stored before its manifest",
			chain: []chainVersion{{id: "v2", manifest: at(k1, later)},
				v1(at(sses3, written.Add(-time.Hour)), at(k1, written), at(k1, written))},
			wantHeads: 1},
		// #2404 review 3, nit 3: under an encrypted HEAD sealed under another
		// key, it is refused for that key: v1's next chunk, under K1, is
		// looked at. Before #2404's round 3 the first, outside KMS, hid it.
		{name: "a chunk outside KMS stored before its manifest, under an encrypted HEAD under another key",
			chain:   []chainVersion{plantedSealed, v1(at(sses3, written.Add(-time.Hour)), at(k1, written), at(k1, written))},
			refused: "v2", keyRefused: true},
		// Under its own key, it reads: v1's first two chunks are HEADed, the
		// second under K1, one more than the search took when it stopped at
		// the first. #2562: and v1's manifest, for its own check of that
		// chunk, which data under the seal key matches only when it passes.
		// #2586: and v1's third chunk, which the walk of a version sealed
		// over v1 compares with the second, the one it judges v1 by.
		{name: "a chunk outside KMS stored before its manifest, under an encrypted HEAD under its key",
			chain: []chainVersion{{id: "v2", encrypted: true, manifest: at(k1, later)},
				v1(at(sses3, written.Add(-time.Hour)), at(k1, written), at(k1, written))},
			wantHeads: 4},
		{name: "a compacted version's chunk outside KMS",
			chain: []chainVersion{{id: "v2", manifest: at(k1, later)},
				v1(at(sses3, written), at(k1, written), at(k1, later))},
			wantHeads: 1},
		// A dataset outside KMS copied to another bucket: aws s3 sync copies
		// a version's manifest before its data. Nothing there shows a key to
		// erase, so it reads as before: two more HEADs of v1's data, and one
		// of its manifest for how it is stored.
		{name: "a dataset outside KMS copied, its data after its manifests",
			chain: []chainVersion{{id: "v2", manifest: at(sses3, written)},
				v1(at(sses3, later), at(sses3, later), at(sses3, written))},
			wantHeads: 4},
		// #2404 review 3, nit 4: with the search past data outside KMS on, the
		// cost is pinned. A dataset moved into KMS, an encrypted version over
		// one wholly outside it, HEADs each of v1's three samples for one
		// under KMS: two more than the search took when it stopped at the
		// first.
		{name: "an encrypted version over one wholly outside KMS",
			chain: []chainVersion{{id: "v2", encrypted: true, manifest: at(k1, later)},
				v1(at(sses3, written.Add(-time.Hour)), at(sses3, written.Add(-time.Hour)), at(sses3, written))},
			wantHeads: 3},
		// A dataset outside KMS takes no more requests: the read dated each
		// manifest it read.
		{name: "a chain outside KMS",
			chain: []chainVersion{{id: "v3", manifest: at(sses3, later), data: ptr(at(sses3, later))},
				{id: "v2", manifest: at(sses3, written), data: ptr(at(sses3, written))},
				v1(at(sses3, written), at(sses3, written), at(sses3, written))},
			wantHeads: 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			build := func() (*storageFakeS3, *ReadChain) {
				f, chain := buildChain(tc.chain)
				if tc.undated {
					for i := range chain.versions {
						chain.versions[i].src.Stored = time.Time{}
					}
				}
				return f, chain
			}
			ctx := context.Background()
			head := tc.chain[0].id

			// verify: CheckHead.
			f, chain := build()
			err := NewManifestStorageGuard(f, "b", "p", head).Chain(chain).CheckHead(ctx)
			switch {
			case tc.storedOver:
				require.Error(t, err)
				named := tc.overNamed
				if named == "" {
					named = chunkOf("v1") + " (and 2 more of its data objects)"
				}
				assert.Contains(t, err.Error(), "s3://b/"+named)
				assert.Contains(t, err.Error(), "copied or re-stored outside KMS, or stored over, since its manifest")
				if tc.chain[0].encrypted {
					// #2541: under an encrypted HEAD, the key v1's data was
					// under, which the HEAD is judged by (#2515), isn't
					// shown, and no flag can name a key that isn't: v2 is
					// unchecked whatever is trusted. It took --trust-manifest-key
					// naming v2's key alone (#2404 review item 6), which got
					// past the keys below too.
					var ue *ManifestUncheckedError
					require.ErrorAs(t, err, &ue)
					assert.Equal(t, "v1", ue.Below)
					assert.ErrorIs(t, err, ErrDataStoredOver)
					f, chain = build()
					g := NewManifestStorageGuard(f, "b", "p", head).Chain(chain).Trust(true).TrustKeys([]string{k2.KMSKeyID})
					require.ErrorAs(t, g.CheckHead(ctx), &ue, "no flag gets past it")
					break
				}
				// #2404 review item 7: a refusal, which plain verify reports
				// as "not trusted", not a check that couldn't run. A refusal
				// doesn't unwrap to its reason, so ErrDataStoredOver is in
				// its message, not its chain.
				assert.ErrorIs(t, err, ErrManifestDowngrade, "verify reports it as not trusted")
				// Item 6: under a plaintext HEAD --trust-plaintext-manifest
				// gets past it.
				f, chain = build()
				g := NewManifestStorageGuard(f, "b", "p", head).Chain(chain).Trust(true)
				require.NoError(t, g.CheckHead(ctx))
				require.NotEmpty(t, g.Notes())
				assert.Contains(t, strings.Join(g.Notes(), "\n"), "or stored over, since its manifest")
			case tc.refused != "":
				require.Error(t, err, "verify must refuse the version")
				assert.ErrorIs(t, err, ErrManifestDowngrade)
				assert.Contains(t, err.Error(), "upload "+tc.refused)
				if tc.refused == "v1" {
					// #2404 review 2, nit 2: a copy outside KMS gets this too.
					assert.Contains(t, err.Error(), "A copy of a dataset under a KMS key that didn't keep its objects")
				}
				if tc.keyRefused {
					assert.ErrorIs(t, err, ErrManifestKeyNotTrusted)
					assert.Contains(t, err.Error(), k1.KMSKeyID, "v1's data under K1, which the HEAD isn't sealed under")
					f, chain = build()
					g := NewManifestStorageGuard(f, "b", "p", head).Chain(chain).Trust(true)
					assert.ErrorIs(t, g.CheckHead(ctx), ErrManifestKeyNotTrusted,
						"--trust-plaintext-manifest doesn't trust a key")
					// #2421: v1's data under K1 is a change of key from K1 to
					// v2's K2, trusted only when both keys are.
					assert.Contains(t, err.Error(), "--trust-manifest-key "+k1.KMSKeyID+" --trust-manifest-key "+k2.KMSKeyID)
					f, chain = build()
					g = NewManifestStorageGuard(f, "b", "p", head).Chain(chain).TrustKeys([]string{k2.KMSKeyID})
					assert.ErrorIs(t, g.CheckHead(ctx), ErrManifestKeyNotTrusted, "v2's key alone doesn't trust the change")
					f, chain = build()
					g = NewManifestStorageGuard(f, "b", "p", head).Chain(chain).TrustKeys([]string{k1.KMSKeyID, k2.KMSKeyID})
					require.NoError(t, g.CheckHead(ctx), "the change of key is v2's key's only doubt")
				}
				if tc.claimRefused {
					assert.NotErrorIs(t, err, ErrManifestKeyNotTrusted)
					assert.Contains(t, err.Error(), "upload v1's plaintext manifest")
					f, chain = build()
					g := NewManifestStorageGuard(f, "b", "p", head).Chain(chain).Trust(true)
					err := g.CheckHead(ctx)
					require.Error(t, err, "--trust-plaintext-manifest doesn't trust a key")
					assert.ErrorIs(t, err, ErrManifestKeyNotTrusted)
					assert.Contains(t, err.Error(), "upload v2's encrypted manifest")
					assert.Contains(t, err.Error(), "--trust-manifest-key "+k2.KMSKeyID)
					assert.Contains(t, err.Error(), "upload v1's plaintext manifest", "the refusal says why")
					f, chain = build()
					g = NewManifestStorageGuard(f, "b", "p", head).Chain(chain).Trust(true).TrustKeys([]string{k2.KMSKeyID})
					require.NoError(t, g.CheckHead(ctx))
					assert.Len(t, g.Notes(), 2, "v1's manifest, and v2's key: %q", g.Notes())
				}
			default:
				require.NoError(t, err)
				assert.Equal(t, tc.wantHeads, f.heads, "HEAD requests")
			}

			// restore: the rest of v1's files, read through the chain.
			f, chain = build()
			g := NewManifestStorageGuard(f, "b", "p", head).Chain(chain).FailReads()
			_, rerr := g.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String("b"), Key: aws.String(c3)})
			if tc.refused == "" {
				require.NoError(t, rerr)
				require.NoError(t, g.Err())
			} else {
				require.Error(t, rerr, "a restore must not read through the version")
				assert.ErrorIs(t, rerr, ErrManifestDowngrade)
				assert.ErrorIs(t, g.Err(), ErrManifestDowngrade)
				assert.Contains(t, g.Err().Error(), "upload "+tc.refused)
			}

			// sync: the check of the chain it builds on. It leaves an encrypted
			// version to reads (#2363), but judges v1 by its data.
			f, chain = build()
			err = NewManifestStorageGuard(f, "b", "p", head).Chain(chain).CheckChain(ctx)
			switch {
			case tc.chain[0].encrypted && !tc.storedOver:
			case tc.storedOver:
				require.Error(t, err, "sync must not build on the version")
				assert.ErrorIs(t, err, ErrManifestDowngrade)
				assert.NotErrorIs(t, err, ErrManifestUnchecked, "a refusal, not a check that couldn't run")
				assert.Contains(t, err.Error(), "or stored over, since its manifest")
				// --trust-plaintext-manifest gets past it, as for a read, and
				// under an encrypted HEAD, which a writer judges once #2363
				// is in, --trust-manifest-key with its key.
				f, chain = build()
				g := NewManifestStorageGuard(f, "b", "p", head).Chain(chain).Trust(true)
				if tc.chain[0].encrypted {
					g.TrustKeys([]string{k2.KMSKeyID})
				}
				require.NoError(t, g.CheckChain(ctx))
				require.NotEmpty(t, g.Notes())
				assert.Contains(t, strings.Join(g.Notes(), "\n"), "or stored over, since its manifest")
			case tc.refused != "":
				require.Error(t, err, "sync must not build on the version")
				assert.ErrorIs(t, err, ErrManifestDowngrade)
			default:
				require.NoError(t, err)
			}
		})
	}
}

// TestManifestStorageGuard_ARefusalReachedFromSeveralWalksIsListedOnce pins
// joinOnce and the judgeClaim cache (#2404 review 2, nit 3). v1's plaintext
// manifest records K1 but is stored outside KMS, and each of its data objects
// found is outside KMS: claimVerdict refuses it, from the walk of each
// version above it as well as its own. The refusal is listed once in what
// CheckChain returns, and, trusted, noted once.
func TestManifestStorageGuard_ARefusalReachedFromSeveralWalksIsListedOnce(t *testing.T) {
	k1 := ObjectEncryption{Algorithm: "aws:kms", KMSKeyID: "arn:aws:kms:us-west-2:111122223333:key/one"}
	sses3 := ObjectEncryption{Algorithm: "AES256"}
	written := kmsManifestsSince.Add(time.Hour)
	later := written.Add(24 * time.Hour)
	at := func(e ObjectEncryption, when time.Time) storedObject { return storedObject{e, when} }
	c1 := UploadKey("p", "v1", "shard-0/chunk-1.tar.zst")
	c2 := UploadKey("p", "v1", "shard-0/chunk-2.tar.zst")
	v1 := chainVersion{id: "v1", manifest: at(sses3, later), data: &storedObject{sses3, written}, claim: k1.KMSKeyID,
		foreign: []string{c1, c2}, extra: map[string]storedObject{c1: at(sses3, written), c2: at(sses3, written)}}
	versions := []chainVersion{{id: "v3", manifest: at(sses3, later)}, {id: "v2", manifest: at(sses3, later)}, v1}
	const refusal = "upload v1's plaintext manifest"

	f, chain := buildChain(versions)
	err := NewManifestStorageGuard(f, "b", "p", "v3").Chain(chain).CheckChain(context.Background())
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrManifestDowngrade)
	assert.Equal(t, 1, strings.Count(err.Error(), refusal), "listed once: %v", err)

	f, chain = buildChain(versions)
	g := NewManifestStorageGuard(f, "b", "p", "v3").Chain(chain).Trust(true)
	require.NoError(t, g.CheckChain(context.Background()))
	assert.Equal(t, 1, strings.Count(strings.Join(g.Notes(), "\n"), refusal), "noted once: %q", g.Notes())
}

// TestManifestStorageGuard_AFurtherSampleThatCantBeReadEndsTheSearch pins
// #2404 review 3, nit 2. Past v1's first chunk, found outside KMS, a HEAD of
// another sample that failed left the first as found. So junk over v1's
// first chunk, an object under SSE-C over its second, whose HEAD S3 refuses
// without its key, and v1's manifest stored again after the junk, under the
// AWS managed key or without the key it records, hid v1's third chunk, under
// K1, from plain verify and the writers: two objects, not every one sampled.
// The failure now ends the search, as a first chunk's does. verify reports
// that it couldn't check the version, sync's check that it couldn't build on
// it, and a read refuses it, which the trust flags get past.
func TestManifestStorageGuard_AFurtherSampleThatCantBeReadEndsTheSearch(t *testing.T) {
	k1 := ObjectEncryption{Algorithm: "aws:kms", KMSKeyID: "arn:aws:kms:us-west-2:111122223333:key/one"}
	k2 := ObjectEncryption{Algorithm: "aws:kms", KMSKeyID: "arn:aws:kms:us-west-2:111122223333:key/two"}
	sses3 := ObjectEncryption{Algorithm: "AES256"}
	awsS3 := ObjectEncryption{Algorithm: "aws:kms", KMSKeyID: "arn:aws:kms:us-west-2:111122223333:key/aws-s3-managed"}
	written := kmsManifestsSince.Add(time.Hour)
	later := written.Add(24 * time.Hour)
	at := func(e ObjectEncryption, when time.Time) storedObject { return storedObject{e, when} }
	c1 := UploadKey("p", "v1", "shard-0/chunk-1.tar.zst")
	c2 := UploadKey("p", "v1", "shard-0/chunk-2.tar.zst")
	c3 := UploadKey("p", "v1", "shard-0/chunk-3.tar.zst")
	sseC := &smithy.GenericAPIError{Code: "BadRequest", Message: "Bad Request"}
	ctx := context.Background()

	for _, tc := range []struct {
		name     string
		manifest storedObject // v1's, stored again after the junk
		claim    string
	}{
		{name: "v1's manifest stored again under the AWS managed key", manifest: at(awsS3, later.Add(time.Hour)),
			claim: k1.KMSKeyID},
		{name: "v1's manifest stored again without the key it records", manifest: at(sses3, later.Add(time.Hour))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			build := func() (*storageFakeS3, *ReadChain) {
				f, chain := buildChain([]chainVersion{{id: "v2", encrypted: true, manifest: at(k2, later)},
					{id: "v1", manifest: tc.manifest, data: &storedObject{sses3, later}, claim: tc.claim,
						foreign: []string{c1, c2, c3},
						extra:   map[string]storedObject{c1: at(sses3, later), c2: at(k1, written), c3: at(k1, written)}}})
				f.headErr = map[string]error{c1: sseC}
				return f, chain
			}

			f, chain := build()
			err := NewManifestStorageGuard(f, "b", "p", "v2").Chain(chain).CheckHead(ctx)
			require.Error(t, err, "verify must not take the version as checked")
			assert.ErrorIs(t, err, sseC, "the HEAD that failed")
			assert.Contains(t, err.Error(), c1)
			assert.Equal(t, 2, f.heads, "v1's first chunk and its second: the search ends at the failure")

			f, chain = build()
			err = NewManifestStorageGuard(f, "b", "p", "v2").Chain(chain).CheckChain(ctx)
			require.Error(t, err, "sync must not build on the version")
			assert.ErrorIs(t, err, ErrManifestUnchecked)
			assert.ErrorIs(t, err, sseC)

			f, chain = build()
			g := NewManifestStorageGuard(f, "b", "p", "v2").Chain(chain).FailReads()
			_, err = g.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String("b"), Key: aws.String(c3)})
			require.Error(t, err, "a restore must not read through the version")
			assert.ErrorIs(t, err, ErrManifestDowngrade)

			// #2541: the trust flags got past it, v2's key among them, and so
			// past the key v1's data is under, K1, which the 400 hid: a change
			// of key from K1 trusted with K2 alone. No flag gets past v2 now:
			// none can name a key that isn't shown.
			f, chain = build()
			g = NewManifestStorageGuard(f, "b", "p", "v2").Chain(chain).FailReads().Trust(true).TrustKeys([]string{k2.KMSKeyID})
			_, err = g.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String("b"), Key: aws.String(c3)})
			require.Error(t, err, "no trust flag gets past it")
			assert.Equal(t, []string{"unchecked v2"}, refusedVersions(g.Err()), "v1's own refusal trusted: %q", g.Notes())
			var ue *ManifestUncheckedError
			require.ErrorAs(t, g.Err(), &ue)
			assert.Equal(t, "v1", ue.Below)
			assert.ErrorIs(t, ue, sseC)
		})
	}
}

// TestManifestStorageGuard_ASampleThatFailsIsJudgedByHowItFailed pins the
// #2404 review's round 4, nits a and c, at the first sample of v1's data and
// at the further ones the search goes on to past one outside KMS.
//
//   - A HEAD that S3 or the network may not fail again (a 5xx, a throttle)
//     leaves the version unchecked. A read fails with ErrManifestUnchecked and
//     the error, and says to run the command again. It was refused as not
//     trusted, with the advice to pass --trust-manifest-key: advice to trust
//     a key, for a failure a retry clears. The trust flags still get past
//     it, as they got past the refusal.
//   - One S3 repeats, as its 400 to a HEAD of an object under SSE-C, is still
//     a refusal.
//   - A 403 ends the search with the version unseen, as at a first sample:
//     the object may be missing, which S3 answers 403 for to a caller without
//     s3:ListBucket. verify says it couldn't check the version, and a read
//     judges each object it reads. Taken as found, the object outside KMS
//     before it refused the version at verify, under a manifest stored again
//     under the AWS managed key. #2569: below v2, sealed over it, that leaves
//     v2 unchecked for every read, whatever is trusted.
func TestManifestStorageGuard_ASampleThatFailsIsJudgedByHowItFailed(t *testing.T) {
	k1 := ObjectEncryption{Algorithm: "aws:kms", KMSKeyID: "arn:aws:kms:us-west-2:111122223333:key/one"}
	sses3 := ObjectEncryption{Algorithm: "AES256"}
	awsS3 := ObjectEncryption{Algorithm: "aws:kms", KMSKeyID: "arn:aws:kms:us-west-2:111122223333:key/aws-s3-managed"}
	written := kmsManifestsSince.Add(time.Hour)
	later := written.Add(24 * time.Hour)
	at := func(e ObjectEncryption, when time.Time) storedObject { return storedObject{e, when} }
	c1 := UploadKey("p", "v1", "shard-0/chunk-1.tar.zst")
	c2 := UploadKey("p", "v1", "shard-0/chunk-2.tar.zst")
	c3 := UploadKey("p", "v1", "shard-0/chunk-3.tar.zst")
	// unavailable is the SDK's error for a HEAD S3 answers 503, with no body.
	unavailable := &smithy.OperationError{ServiceID: "S3", OperationName: "HeadObject", Err: &awshttp.ResponseError{
		ResponseError: &smithyhttp.ResponseError{
			Response: &smithyhttp.Response{Response: &http.Response{StatusCode: http.StatusServiceUnavailable}},
			Err:      &smithy.GenericAPIError{Code: "ServiceUnavailable", Message: "Service Unavailable"},
		},
	}}
	slowDown := &smithy.GenericAPIError{Code: "SlowDown", Message: "Please reduce your request rate"}
	internal := &smithy.GenericAPIError{Code: "InternalError", Message: "We encountered an internal error. Please try again."}
	sseC := &smithy.GenericAPIError{Code: "BadRequest", Message: "Bad Request"}
	// sseCSent is the SDK's own error for that 400 (#2404 review round 5,
	// nit 5): a status, which passingFailure reads first.
	sseCSent := sdkHeadError(http.StatusBadRequest, "BadRequest", "Bad Request")
	denied := &smithy.GenericAPIError{Code: "AccessDenied", Message: "Access Denied"}
	ctx := context.Background()

	// genuine is a #1527-shaped v1: its first chunks outside KMS, stored
	// before its manifest, which is stored under K1, the key it records, as
	// are its later chunks. v2, encrypted under K1, builds on it. Nothing a
	// HEAD that succeeds finds refuses either.
	genuine := []chainVersion{{id: "v2", encrypted: true, manifest: at(k1, later)},
		{id: "v1", manifest: at(k1, later), data: &storedObject{sses3, written}, claim: k1.KMSKeyID,
			foreign: []string{c1, c2, c3},
			extra:   map[string]storedObject{c1: at(sses3, written), c2: at(k1, written), c3: at(k1, written)}}}
	// planted is v1 with junk SSE-S3 over its first chunks, and its manifest
	// stored again after it under the AWS managed key.
	planted := []chainVersion{{id: "v2", encrypted: true, manifest: at(k1, later)},
		{id: "v1", manifest: at(awsS3, later.Add(time.Hour)), data: &storedObject{sses3, later}, claim: k1.KMSKeyID,
			foreign: []string{c1, c2, c3},
			extra:   map[string]storedObject{c1: at(sses3, later), c2: at(sses3, later), c3: at(k1, written)}}}
	genuineThird := slices.Clone(genuine)
	genuineThird[1].extra = map[string]storedObject{c1: at(sses3, written), c2: at(sses3, written), c3: at(k1, written)}

	type outcome int
	const (
		unchecked outcome = iota // a read fails with ErrManifestUnchecked, and says to retry
		refused                  // a read refuses the version for the failure
		unseen                   // the search ends with the version unseen
	)
	for _, tc := range []struct {
		name   string
		chain  []chainVersion
		sample int // which of v1's data objects fails: 0 its first, then c1 and c2
		err    error
		want   outcome
	}{
		{name: "a 503 at the first sample", chain: genuine, sample: 0, err: unavailable, want: unchecked},
		{name: "a 503 at the second sample", chain: genuine, sample: 1, err: unavailable, want: unchecked},
		{name: "a 503 at the third sample", chain: genuineThird, sample: 2, err: unavailable, want: unchecked},
		{name: "SlowDown at the second sample", chain: genuine, sample: 1, err: slowDown, want: unchecked},
		{name: "SlowDown at the third sample", chain: genuineThird, sample: 2, err: slowDown, want: unchecked},
		{name: "InternalError at the second sample", chain: genuine, sample: 1, err: internal, want: unchecked},
		{name: "SSE-C's 400 at the second sample", chain: genuine, sample: 1, err: sseC, want: refused},
		{name: "SSE-C's 400 at the third sample", chain: genuineThird, sample: 2, err: sseC, want: refused},
		{name: "SSE-C's 400, as the SDK gives it, at the first sample", chain: genuine, sample: 0, err: sseCSent, want: refused},
		{name: "SSE-C's 400, as the SDK gives it, at the second sample", chain: genuine, sample: 1, err: sseCSent, want: refused},
		{name: "SSE-C's 400, as the SDK gives it, at the third sample", chain: genuineThird, sample: 2, err: sseCSent, want: refused},
		{name: "a 403 at the second sample, under a planted manifest", chain: planted, sample: 1, err: denied, want: unseen},
		{name: "a 403 at the third sample, under a planted manifest", chain: planted, sample: 2, err: denied, want: unseen},
	} {
		t.Run(tc.name, func(t *testing.T) {
			build := func() (*storageFakeS3, *ReadChain) {
				f, chain := buildChain(tc.chain)
				f.headErr = map[string]error{[]string{chunkOf("v1"), c1, c2}[tc.sample]: tc.err}
				return f, chain
			}

			f, chain := build()
			err := NewManifestStorageGuard(f, "b", "p", "v2").Chain(chain).CheckHead(ctx)
			require.Error(t, err, "verify must not take the version as checked")
			if tc.want == unseen {
				// #2569: in the refusal's words, not as S3's.
				assertUnseenBelow2569(t, err, "v2", "v1")
				assert.Contains(t, err.Error(), tc.err.Error(), "verify reports the HEAD that failed")
			} else {
				assert.ErrorIs(t, err, tc.err, "verify reports the HEAD that failed")
			}
			assert.NotErrorIs(t, err, ErrManifestDowngrade, "as not checked, not as a refusal")
			heads := tc.sample + 1
			if tc.want == unseen {
				heads++ // and the object's other key, as of one that may be missing (#2133)
			}
			assert.Equal(t, heads, f.heads, "the search ends at the failure")

			f, chain = build()
			err = NewManifestStorageGuard(f, "b", "p", "v2").Chain(chain).CheckChain(ctx)
			if tc.want == unseen {
				// Judged by the key it records, as at a first sample's 403
				// (judgeClaim): stored under a KMS key, it passes, as that
				// can't tell one KMS key from another.
				require.NoError(t, err)
			} else {
				require.Error(t, err, "sync must not build on the version")
				assert.ErrorIs(t, err, ErrManifestUnchecked)
				assert.ErrorIs(t, err, tc.err)
			}

			f, chain = build()
			g := NewManifestStorageGuard(f, "b", "p", "v2").Chain(chain).FailReads()
			_, err = g.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String("b"), Key: aws.String(c3)})
			require.Error(t, err, "a restore must not read through the version")
			switch tc.want {
			case unchecked:
				assert.ErrorIs(t, err, ErrManifestUnchecked)
				assert.ErrorIs(t, err, tc.err)
				assert.NotErrorIs(t, err, ErrManifestDowngrade, "nothing showed the manifest isn't trusted")
				assert.Contains(t, err.Error(), "That is a failure S3 or the network may not repeat")
				assert.NotContains(t, err.Error(), "run the command again", "the command's hint says so (round 5, nit 5)")
				assert.NotContains(t, err.Error(), "--trust-manifest-key", "no advice to trust a key for it")
				assert.NotContains(t, err.Error(), "--trust-plaintext-manifest")
				assert.ErrorIs(t, g.Err(), ErrManifestUnchecked, "verify --deep fails on it")
			case refused:
				assert.ErrorIs(t, err, ErrManifestDowngrade)
				assert.Contains(t, err.Error(), tc.err.Error())
				// #2541: v1's own check refuses it; v2, judged by v1's key,
				// is left unchecked, as no flag can name a key not shown.
				assert.ElementsMatch(t, []string{"refused v1", "unchecked v2"}, refusedVersions(g.Err()))
			case unseen:
				// Judged by the object read: c3, under K1, beside v1's
				// manifest stored under the AWS managed key.
				assert.ErrorIs(t, err, ErrManifestDowngrade)
				assert.NotErrorIs(t, err, tc.err, "the 403 decides nothing")
			}

			f, chain = build()
			g = NewManifestStorageGuard(f, "b", "p", "v2").Chain(chain).FailReads().Trust(true).TrustKeys([]string{k1.KMSKeyID})
			_, err = g.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String("b"), Key: aws.String(c3)})
			if tc.want == unseen {
				assertUnseenBelow2569(t, err, "v2", "v1") // #2569: whatever is trusted
				return
			}
			// #2541: they get past v1's own check, but not v2's, which is
			// judged by the key of v1's data (#2515): the failure hid it, and
			// no flag can name a key that isn't shown. A retry that HEADs the
			// data reads, as the chain is genuine.
			require.Error(t, err, "no trust flag gets past v2")
			assert.Equal(t, []string{"unchecked v2"}, refusedVersions(g.Err()))
			var ue *ManifestUncheckedError
			require.ErrorAs(t, g.Err(), &ue)
			assert.Equal(t, "v1", ue.Below)
			assert.NotContains(t, ue.Error(), "--trust-", "no flag gets past it, so none is named")
			f, chain = buildChain(tc.chain)
			g = NewManifestStorageGuard(f, "b", "p", "v2").Chain(chain).FailReads()
			_, err = g.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String("b"), Key: aws.String(c3)})
			require.NoError(t, err, "run again, it reads")
			require.NoError(t, g.Err())
		})
	}
}

// timeoutErr is a net.Error a request that got no answer fails with.
type timeoutErr struct{}

func (timeoutErr) Error() string   { return "i/o timeout" }
func (timeoutErr) Timeout() bool   { return true }
func (timeoutErr) Temporary() bool { return true }

// TestPassingFailure pins what the #2404 review's round 4, nit a, leaves a
// version unchecked for: a failure S3 or the network may not repeat. S3's
// answer to the request itself, which a retry gets again, isn't one.
func TestPassingFailure(t *testing.T) {
	// sent is the SDK's error for a HEAD whose request got no answer, for err.
	sent := func(err error) error {
		return &smithy.OperationError{ServiceID: "S3", OperationName: "HeadObject", Err: &smithyhttp.RequestSendError{
			Err: &url.Error{Op: "Head", URL: "https://b.s3.us-west-2.amazonaws.com/k", Err: err},
		}}
	}
	status := func(code int, apiCode string) error {
		return &smithy.OperationError{ServiceID: "S3", OperationName: "HeadObject", Err: &awshttp.ResponseError{
			ResponseError: &smithyhttp.ResponseError{
				Response: &smithyhttp.Response{Response: &http.Response{StatusCode: code}},
				Err:      &smithy.GenericAPIError{Code: apiCode},
			},
		}}
	}
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{name: "503", err: status(http.StatusServiceUnavailable, "ServiceUnavailable"), want: true},
		{name: "503 SlowDown", err: status(http.StatusServiceUnavailable, "SlowDown"), want: true},
		{name: "500", err: status(http.StatusInternalServerError, "InternalError"), want: true},
		{name: "429", err: status(http.StatusTooManyRequests, "TooManyRequests"), want: true},
		{name: "SlowDown, no status", err: &smithy.GenericAPIError{Code: "SlowDown"}, want: true},
		{name: "InternalError, no status", err: &smithy.GenericAPIError{Code: "InternalError"}, want: true},
		{name: "a timeout", err: fmt.Errorf("HEAD s3://b/k: %w", timeoutErr{}), want: true},
		{name: "a deadline", err: fmt.Errorf("HEAD s3://b/k: %w", context.DeadlineExceeded), want: true},
		{name: "400 for SSE-C", err: status(http.StatusBadRequest, "BadRequest")},
		{name: "BadRequest, no status", err: &smithy.GenericAPIError{Code: "BadRequest"}},
		{name: "403", err: status(http.StatusForbidden, "Forbidden")},
		{name: "AccessDenied", err: &smithy.GenericAPIError{Code: "AccessDenied"}},
		{name: "a 500 code under a 400 status", err: status(http.StatusBadRequest, "InternalError")},
		{name: "cancelled", err: fmt.Errorf("HEAD s3://b/k: %w", context.Canceled)},
		{name: "none", err: nil},
		{name: "another failure", err: errors.New("HEAD s3://b/k: something else")},
		// #2404 review round 5, nit 4: a 5xx that S3 gives again, and a
		// certificate that doesn't verify, aren't passing.
		{name: "502", err: status(http.StatusBadGateway, "BadGateway"), want: true},
		{name: "504", err: status(http.StatusGatewayTimeout, "GatewayTimeout"), want: true},
		{name: "501", err: status(http.StatusNotImplemented, "NotImplemented")},
		{name: "505", err: status(http.StatusHTTPVersionNotSupported, "HTTPVersionNotSupported")},
		{name: "a reset connection", err: sent(&net.OpError{Op: "read", Net: "tcp", Err: syscall.ECONNRESET}), want: true},
		{name: "a timeout, as the SDK sends it", err: sent(timeoutErr{}), want: true},
		{name: "an unknown certificate authority",
			err: sent(&tls.CertificateVerificationError{Err: x509.UnknownAuthorityError{Cert: &x509.Certificate{}}})},
		{name: "a certificate for another host", err: sent(x509.HostnameError{Certificate: &x509.Certificate{}, Host: "b.s3.amazonaws.com"})},
		{name: "an expired certificate", err: sent(x509.CertificateInvalidError{Cert: &x509.Certificate{}, Reason: x509.Expired})},
		// #2404 review round 6, nit 3: no answer is a refused connection, or
		// a DNS lookup that failed, too; no TLS failure is passing.
		{name: "a refused connection",
			err:  sent(&net.OpError{Op: "dial", Net: "tcp", Err: &os.SyscallError{Syscall: "connect", Err: syscall.ECONNREFUSED}}),
			want: true},
		{name: "a DNS lookup that failed",
			err: sent(&net.OpError{Op: "dial", Net: "tcp", Err: &net.DNSError{Err: "no such host",
				Name: "b.s3.us-west-2.amazonaws.com", IsNotFound: true}}),
			want: true},
		{name: "a TLS alert S3 sent", err: sent(&net.OpError{Op: "remote error", Err: errors.New("tls: handshake failure")})},
		{name: "a TLS alert the client sent", err: sent(&net.OpError{Op: "local error", Err: errors.New("tls: unexpected message")})},
		{name: "an answer that isn't TLS",
			err: sent(tls.RecordHeaderError{Msg: "first record does not look like a TLS handshake"})},
		{name: "a TLS alert, over QUIC", err: sent(tls.AlertError(40))},
		// #2404 review round 7, nit 3: but a record whose MAC didn't verify
		// was damaged on the way, which a retry may not repeat.
		{name: "a bad record MAC the client found",
			err: sent(&net.OpError{Op: "local error", Err: errors.New("tls: bad record MAC")}), want: true},
		{name: "a bad record MAC S3 found",
			err: sent(&net.OpError{Op: "remote error", Err: errors.New("tls: bad record MAC")}), want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, passingFailure(tc.err))
		})
	}
}
