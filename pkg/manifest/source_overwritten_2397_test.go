package manifest

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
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
		wantHeads  int // CheckHead's HEAD requests, when nothing is refused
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
		{name: "every chunk found stored over, of a version that records its key",
			chain: []chainVersion{plantedPlain, func() chainVersion {
				v := v1(at(sses3, later), at(sses3, later), at(sses3, written))
				v.claim, v.extra[c3] = k1.KMSKeyID, at(k1, written)
				return v
			}()},
			refused: "v2", storedOver: true},
		// #2404 review item 4: the junk dated before v1's manifest again, by
		// storing v1's manifest over too, outside KMS. v1's manifest records
		// K1 and is stored outside KMS since v0.44.0, which judgeClaim
		// refuses; only a read of v1's data under K1 refused it.
		{name: "v1's manifest stored again outside KMS, after junk over its first chunk",
			chain: []chainVersion{plantedPlain, func() chainVersion {
				v := v1(at(sses3, later), at(k1, written), at(sses3, later.Add(time.Hour)))
				v.claim = k1.KMSKeyID
				return v
			}()},
			refused: "v1"},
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
		// Genuine data outside KMS: stored before its manifest, as a resume
		// before v0.51.0 that added --kms-key-id stored what it uploaded
		// first (#1527); and a version compacted since, whose manifest was
		// rewritten.
		{name: "a chunk outside KMS stored before its manifest",
			chain: []chainVersion{{id: "v2", manifest: at(k1, later)},
				v1(at(sses3, written.Add(-time.Hour)), at(k1, written), at(k1, written))},
			wantHeads: 1},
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
				assert.Contains(t, err.Error(), "s3://b/"+chunkOf("v1")+" (and 2 more of its data objects)")
				// #2404 review item 7: a refusal, which plain verify reports
				// as "not trusted", not a check that couldn't run. A refusal
				// doesn't unwrap to its reason, so ErrDataStoredOver is in
				// its message, not its chain.
				assert.ErrorIs(t, err, ErrManifestDowngrade, "verify reports it as not trusted")
				assert.Contains(t, err.Error(), "copied or re-stored outside KMS, or stored over, since its manifest")
				// Item 6: under a plaintext HEAD --trust-plaintext-manifest
				// gets past it; under an encrypted one it is the HEAD's key
				// that isn't shown, so it takes --trust-manifest-key.
				f, chain = build()
				g := NewManifestStorageGuard(f, "b", "p", head).Chain(chain).Trust(true)
				if tc.chain[0].encrypted {
					assert.ErrorIs(t, g.CheckHead(ctx), ErrManifestKeyNotTrusted)
					f, chain = build()
					g = NewManifestStorageGuard(f, "b", "p", head).Chain(chain).TrustKeys([]string{k2.KMSKeyID})
				}
				require.NoError(t, g.CheckHead(ctx))
				require.NotEmpty(t, g.Notes())
				assert.Contains(t, strings.Join(g.Notes(), "\n"), "or stored over, since its manifest")
			case tc.refused != "":
				require.Error(t, err, "verify must refuse the version")
				assert.ErrorIs(t, err, ErrManifestDowngrade)
				assert.Contains(t, err.Error(), "upload "+tc.refused)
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
