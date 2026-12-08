//go:build integration

package cmd

import (
	"bytes"
	"context"
	"io"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestVerify_AFinalManifestStoredEarlierInTheReadOrder pins #1967 at the
// check the write makes (syncParent.verify), as the issue has it: a version
// whose manifest is judged at one key is listed, a final manifest is stored
// at a key a read tries before it, and the write is refused, since a reader
// now resolves the version by the newer one. The objects are bytes the
// check lists, not read.
func TestVerify_AFinalManifestStoredEarlierInTheReadOrder(t *testing.T) {
	const id = "20261207-1967abcdef012345"
	at := func(prefix string, base int, name string) string {
		return manifest.UploadsPrefixes(prefix)[base] + id + "/" + name
	}
	const current, legacy = 0, 1
	for _, tc := range []struct {
		name, prefix   string
		judged, stored func(prefix string) string
		refused        bool
	}{
		{"a current-key manifest stored beside the legacy one judged", "verify-1967-legacy",
			func(p string) string { return at(p, legacy, manifest.ManifestFileNameGZ) },
			func(p string) string { return at(p, current, manifest.ManifestFileNameGZ) }, true},
		{"an encrypted manifest stored beside the plaintext one judged", "verify-1967-encrypted",
			func(p string) string { return at(p, current, manifest.ManifestFileNameGZ) },
			func(p string) string { return at(p, current, manifest.EncryptedManifestFileNameGZ) }, true},
		{"a legacy manifest stored beside the current one judged", "verify-1967-control",
			func(p string) string { return at(p, current, manifest.ManifestFileNameGZ) },
			func(p string) string { return at(p, legacy, manifest.ManifestFileNameGZ) }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			e := newUploadEmulator(t)
			put := func(key, body string) {
				t.Helper()
				_, err := e.s3.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(key),
					Body: bytes.NewReader([]byte(body))})
				require.NoError(t, err)
			}
			put(tc.judged(tc.prefix), "cargoship-test 1967 the manifest judged")
			put(manifest.UploadsPrefix(tc.prefix)+id+"/shard-1/chunk-1.tar.zst", "cargoship-test 1967 a chunk")
			p, err := incrementalParent(ctx, io.Discard, e.s3, e.bucket, tc.prefix, id, parentRole{})
			require.NoError(t, err)
			require.NotNil(t, p)
			require.NoError(t, p.verify(ctx), "nothing changed yet")

			put(tc.stored(tc.prefix), "cargoship-test 1967 a manifest stored after the judgment")
			err = p.verify(ctx)
			if !tc.refused {
				assert.NoError(t, err, "a reader still resolves the version by the manifest judged")
				return
			}
			require.Error(t, err, "a reader now resolves the version by %s", tc.stored(tc.prefix))
			t.Log(err)
			assert.ErrorContains(t, err, "was rewritten (as a dataset prune compacts a version)")
		})
	}
}

// TestCheckIncrementalParentData_AManifestStoredEarlierBeforeTheSecondListing
// pins #1971's review: when the version an `upload --incremental` builds on
// is listed again after its manifest is read (#1761 review round 3), that
// listing is the snapshot the write is checked against. A final manifest
// stored between the read and that listing, at a key a read tries before
// the one read, as a balance or a prune of a legacy-root version that
// writes the current key and stops before RemoveLegacyManifests stores one,
// was in the snapshot, so the check took it for the manifest judged and the
// upload exited 0. Such a key is left out of the snapshot unless the first
// listing held it, unchanged.
func TestCheckIncrementalParentData_AManifestStoredEarlierBeforeTheSecondListing(t *testing.T) {
	t.Run("stored after the read, it refuses the upload", func(t *testing.T) {
		e := newUploadEmulator(t)
		const prefix = "incr-relist-earlier-1967"
		var before []types.Object
		src, _, v1, prev := rebalancedVersionWith(t, e, prefix, func(id string) { before = listRoot(t, e, prefix, id) })
		earlier := manifest.UploadsPrefix(prefix) + v1 + "/" + manifest.EncryptedManifestFileNameGZ
		sl := newStaleRootList(t, e, prefix, v1, before, 0)
		sl.afterRead = func() {
			_, err := e.s3.PutObject(context.Background(), &s3.PutObjectInput{Bucket: aws.String(e.bucket),
				Key: aws.String(earlier), Body: bytes.NewReader([]byte("cargoship-test 1967 stored after the read"))})
			require.NoError(t, err)
		}
		endpointFor1625(t, sl.url)

		touchFile(t, src, "f000.dat", "cargoship-test 1967 f000, version two\n", time.Now().Add(-time.Hour))
		out, err := e.upload(t, src, prefix, "--direct-upload=false", "--incremental", "--prev-manifest", prev)
		require.Positive(t, sl.stale.Load(), "the version was never listed before its manifest was read:\n%s", out)
		require.Positive(t, sl.passed.Load(), "the version was never listed again:\n%s", out)
		require.Positive(t, sl.rewrites.Load(), "no manifest was stored after the read:\n%s", out)
		require.Error(t, err, "a reader resolves the version by %s now:\n%s", earlier, out)
		t.Log(err)
		assert.ErrorContains(t, err, "upload "+v1+", --prev-manifest) was rewritten (as a dataset prune compacts a version)")
	})

	// A reader that reads the plaintext form first judges it beside an
	// encrypted manifest the version already held; left out of the snapshot,
	// that one refused every such upload.
	t.Run("held by the first listing, it keeps the second listing", func(t *testing.T) {
		ctx := context.Background()
		e := newUploadEmulator(t)
		const prefix = "incr-relist-held-1967"
		var before []types.Object
		_, _, v1, prev := rebalancedVersionWith(t, e, prefix, func(id string) { before = listRoot(t, e, prefix, id) })
		local, err := manifest.LoadManifestFromFile(prev)
		require.NoError(t, err)
		held := manifest.UploadsPrefix(prefix) + v1 + "/" + manifest.EncryptedManifestFileNameGZ
		body := []byte("cargoship-test 1967 held by the first listing")
		put, err := e.s3.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(held),
			Body: bytes.NewReader(body)})
		require.NoError(t, err)
		before = append(before, types.Object{Key: aws.String(held), ETag: put.ETag, Size: aws.Int64(int64(len(body)))})
		after := rootKeys(listRoot(t, e, prefix, v1))
		require.Contains(t, after, held)
		sl := newStaleRootList(t, e, prefix, v1, before, 0)
		client := s3.NewFromConfig(aws.Config{Region: testRegion, BaseEndpoint: aws.String(sl.url),
			Credentials: e.s3.Options().Credentials}, func(o *s3.Options) { o.UsePathStyle = true })
		listed, err := incrementalParent(ctx, io.Discard, client, e.bucket, prefix, v1, parentRole{})
		require.NoError(t, err)

		store := syncManifestStore{s3: client, bucket: e.bucket, prefix: prefix}
		require.NoError(t, checkIncrementalParentData(ctx, io.Discard, listed, parentRole{}, local,
			storedVersion(store, v1, false)))
		require.Positive(t, sl.passed.Load(), "the version was never listed again")
		assert.Equal(t, after, listed.objects, "the second listing, as it is")
		assert.NoError(t, listed.verify(ctx), "the check at the write passes")
	})
}
