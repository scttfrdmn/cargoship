//go:build integration

package cmd

import (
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

// rewriteManifest1796 rewrites upload id's plaintext manifest as a `cargoship
// dataset prune` that compacts it would: other bytes, so another ETag, naming
// the same objects.
func rewriteManifest1796(t *testing.T, e *uploadEmulator, prefix, id string) {
	t.Helper()
	ctx := context.Background()
	m, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, id)
	require.NoError(t, err)
	m.Hostname = "cargoship-test-1796-rewritten-after-the-read"
	require.NoError(t, m.UploadToS3(ctx, e.s3, true))
}

// TestCheckIncrementalParentData_ARewriteAfterTheReadIsCaughtAtTheWrite pins
// #1796 item 1. The version an `upload --incremental` builds on is listed,
// then its stored manifest is read and judged (#1746), and when the listing
// doesn't hold what it names, as after a `cargoship balance --execute`
// between the two, it is listed again, and that listing is the snapshot the
// write is checked against (#1761 review round 3). A rewrite of the manifest
// between the read and the second listing was in that snapshot, so the
// write didn't see it, and the version was recorded on a manifest the check
// never judged. The snapshot now holds the ETag of the manifest object read,
// so the write sees the rewrite, as #1562 has it see one after the judgment.
func TestCheckIncrementalParentData_ARewriteAfterTheReadIsCaughtAtTheWrite(t *testing.T) {
	t.Run("the upload is refused at the write", func(t *testing.T) {
		e := newUploadEmulator(t)
		const prefix = "incr-relist-rewrite-1796"
		var before []types.Object
		src, _, v1, prev := rebalancedVersionWith(t, e, prefix, func(id string) { before = listRoot(t, e, prefix, id) })
		sl := newStaleRootList(t, e, prefix, v1, before, 0)
		sl.afterRead = func() { rewriteManifest1796(t, e, prefix, v1) }
		endpointFor1625(t, sl.url)

		touchFile(t, src, "f000.dat", "cargoship-test 1796 f000, version two\n", time.Now().Add(-time.Hour))
		out, err := e.upload(t, src, prefix, "--direct-upload=false", "--incremental", "--prev-manifest", prev)
		require.Positive(t, sl.stale.Load(), "the version was never listed before its manifest was read:\n%s", out)
		require.Positive(t, sl.passed.Load(), "the version was never listed again:\n%s", out)
		require.Positive(t, sl.rewrites.Load(), "the manifest was never rewritten:\n%s", out)
		require.Error(t, err, "the manifest judged isn't the one stored:\n%s", out)
		t.Log(err)
		assert.ErrorContains(t, err, "upload "+v1+", --prev-manifest) was rewritten (as a dataset prune compacts a version)")
		assert.ErrorContains(t, err, "so it was not recorded")
	})

	t.Run("a manifest unchanged since the read keeps the second listing", func(t *testing.T) {
		ctx := context.Background()
		e := newUploadEmulator(t)
		const prefix = "incr-relist-unchanged-1796"
		var before []types.Object
		_, _, v1, prev := rebalancedVersionWith(t, e, prefix, func(id string) { before = listRoot(t, e, prefix, id) })
		local, err := manifest.LoadManifestFromFile(prev)
		require.NoError(t, err)
		after := rootKeys(listRoot(t, e, prefix, v1))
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

// TestStoredVersion_ReportsTheETagOfTheObjectItParsed pins the read #1796's
// snapshot takes its ETag from: the manifest object whose bytes the read
// parsed, the encrypted one for a version with an encrypted manifest, whichever
// form it tries first, and the plaintext one otherwise. readVersion, which
// every other caller uses, reports none.
func TestStoredVersion_ReportsTheETagOfTheObjectItParsed(t *testing.T) {
	ctx := context.Background()
	e := newUploadEmulator(t) // KMS: skips without the emulator
	key := e.newKey(t)
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 1796 a\n"})
	const prefix = "stored-version-etag-1796"
	_, err := e.upload(t, src, prefix+"/enc", "--kms-key-id", key, "--encrypt-manifest")
	require.NoError(t, err)
	_, err = e.upload(t, src, prefix+"/plain")
	require.NoError(t, err)
	store := func(prefix string) syncManifestStore {
		return syncManifestStore{s3: e.s3, kms: e.kms, bucket: e.bucket, prefix: prefix}
	}
	etagOf := func(key string) string {
		t.Helper()
		head, err := e.s3.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(key)})
		require.NoError(t, err)
		return aws.ToString(head.ETag)
	}
	for _, tc := range []struct {
		name, prefix, name1 string
		encrypted, first    bool
	}{
		{"an encrypted manifest, read encrypted first", prefix + "/enc", manifest.EncryptedManifestFileNameGZ, true, true},
		{"an encrypted manifest, read plaintext first", prefix + "/enc", manifest.EncryptedManifestFileNameGZ, true, false},
		{"a plaintext manifest, read encrypted first", prefix + "/plain", manifest.ManifestFileNameGZ, false, true},
		{"a plaintext manifest, read plaintext first", prefix + "/plain", manifest.ManifestFileNameGZ, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id := uploadIDFromKeys(t, tc.prefix, e.keys(t, tc.prefix))
			want := manifest.UploadsPrefix(tc.prefix) + id + "/" + tc.name1
			_, src, err := storedVersion(store(tc.prefix), id, tc.first)(ctx)
			require.NoError(t, err)
			assert.Equal(t, tc.encrypted, src.Encrypted)
			assert.Equal(t, want, src.Key)
			assert.Equal(t, etagOf(want), src.ETag)

			_, plain, err := store(tc.prefix).readVersion(ctx, id, tc.first)
			require.NoError(t, err)
			assert.Empty(t, plain.ETag, "readVersion's callers see no change")
		})
	}
}
