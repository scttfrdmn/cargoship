//go:build integration

package cmd

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// allBucketKeys lists every key in the emulator bucket.
func allBucketKeys(t *testing.T, e *uploadEmulator) []string {
	t.Helper()
	var keys []string
	p := s3.NewListObjectsV2Paginator(e.s3, &s3.ListObjectsV2Input{Bucket: aws.String(e.bucket)})
	for p.HasMorePages() {
		page, err := p.NextPage(context.Background())
		require.NoError(t, err)
		for _, o := range page.Contents {
			keys = append(keys, aws.ToString(o.Key))
		}
	}
	return keys
}

// finalManifestKeys returns the keys of every final plaintext manifest in the
// bucket, wherever it was written.
func finalManifestKeys(t *testing.T, e *uploadEmulator) []string {
	t.Helper()
	var out []string
	for _, k := range allBucketKeys(t, e) {
		if strings.HasSuffix(k, "/"+manifest.ManifestFileNameGZ) {
			out = append(out, k)
		}
	}
	return out
}

// uploadIDOfManifestKey returns the segment before the manifest name.
func uploadIDOfManifestKey(key string) string {
	parts := strings.Split(key, "/")
	return parts[len(parts)-2]
}

// TestSync_PrefixFormsFindThePreviousManifest pins #1012. A bucket root, a
// prefix typed with a trailing slash, and a prefix with its own "uploads"
// segment each made every sync a full re-upload and a new chain root: the
// manifest went to "/uploads/…" or "p//uploads/…", or the lister parsed the
// wrong segment as the upload ID.
func TestSync_PrefixFormsFindThePreviousManifest(t *testing.T) {
	for _, tc := range []struct {
		name, prefix, wantManifestPrefix string
	}{
		{"bucket root", "", "uploads/"},
		{"trailing slash", "backups/", "backups/uploads/"},
		{"prefix with an uploads segment", "team/uploads", "team/uploads/uploads/"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test a\n", "sub/b.txt": "cargoship-test b\n"})
			require.NoError(t, runSyncCmd(t, e, src, tc.prefix))
			keys := finalManifestKeys(t, e)
			require.Len(t, keys, 1)
			assert.True(t, strings.HasPrefix(keys[0], tc.wantManifestPrefix), "manifest key %q, want it under %q", keys[0], tc.wantManifestPrefix)
			for _, k := range allBucketKeys(t, e) {
				assert.False(t, strings.HasPrefix(k, "/") || strings.Contains(k, "//"), "key %q has an empty segment", k)
			}

			require.NoError(t, runSyncCmd(t, e, src, tc.prefix))
			assert.Len(t, finalManifestKeys(t, e), 1, "an unchanged tree must not be re-uploaded")

			touchFile(t, src, "a.txt", "cargoship-test a, version two\n", time.Now().Add(-time.Hour))
			require.NoError(t, runSyncCmd(t, e, src, tc.prefix))
			keys = finalManifestKeys(t, e)
			require.Len(t, keys, 2)
			for _, k := range keys {
				m, err := manifest.DownloadFromS3(context.Background(), e.s3, e.bucket, tc.prefix, uploadIDOfManifestKey(k))
				require.NoError(t, err)
				if m.PreviousManifestID != "" {
					assert.Equal(t, int64(1), m.TotalFiles, "the second version must be an increment")
					return
				}
			}
			t.Fatalf("no version chains to the first: %v", keys)
		})
	}
}

// TestDelete_ChainGuardAtBucketRoot pins the scope-3 part of #1012: at a bucket
// root the manifests went to "/uploads/…", the guard listed "uploads/", saw no
// versions, and let v1 be deleted from under v2.
func TestDelete_ChainGuardAtBucketRoot(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test a\n", "b.txt": "cargoship-test b\n"})
	upload := func(args ...string) {
		t.Helper()
		c := NewUploadCmd()
		c.SetArgs(append([]string{src, "s3://" + e.bucket, "--region", testRegion, "--quiet", "--ignore-budget"}, args...))
		c.SilenceUsage = true
		require.NoError(t, c.Execute())
	}
	upload()
	keys := finalManifestKeys(t, e)
	require.Len(t, keys, 1)
	v1 := uploadIDOfManifestKey(keys[0])
	m1, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, "", v1)
	require.NoError(t, err)
	raw, err := m1.ToJSON()
	require.NoError(t, err)
	prev := filepath.Join(t.TempDir(), "v1.json")
	require.NoError(t, os.WriteFile(prev, raw, 0o600))

	touchFile(t, src, "a.txt", "cargoship-test a, version two\n", time.Now().Add(-time.Hour))
	upload("--incremental", "--prev-manifest", prev)
	require.Len(t, finalManifestKeys(t, e), 2)

	// The guard's own inputs: what it lists, and what it finds depending on v1.
	// (The command itself would go on to prompt on stdin when it finds nothing.)
	all, unreadable, err := listUploadManifestsChecked(ctx, e.s3, e.kms, e.bucket, "")
	require.NoError(t, err)
	assert.Empty(t, unreadable)
	assert.Len(t, all, 2, "the guard must see both versions at the bucket root")
	assert.NotEmpty(t, manifest.DependentUploads(v1, all), "v2 chains through v1, so deleting v1 must be refused")
}

// TestSync_LegacySlashedChunkedPredecessorGetsAFullVersion: before #1012 a
// chunked sync to "s3://b/p/" stored its chunks at "p//uploads/…", which a
// restore never reads. Extending that chain would leave the new version's
// unchanged files pointing at them, so sync writes a full version instead.
func TestSync_LegacySlashedChunkedPredecessorGetsAFullVersion(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test a\n", "b.txt": "cargoship-test b\n"})
	abs, err := filepath.Abs(src)
	require.NoError(t, err)
	legacy := &manifest.Manifest{Version: manifest.ManifestVersion, UploadID: "20200101-legacy01", Bucket: e.bucket,
		Prefix: "p/", SourcePath: abs, CreatedAt: time.Now().Add(-time.Hour),
		Chunks: []manifest.ChunkEntry{{ID: 0, S3Key: "uploads/20200101-legacy01/shard-0/chunk-0.tar.zst"}}}
	for _, rel := range []string{"a.txt", "b.txt"} {
		fi, err := os.Stat(filepath.Join(src, rel))
		require.NoError(t, err)
		legacy.Files = append(legacy.Files, manifest.FileEntry{Path: filepath.Join(abs, rel), Size: fi.Size(),
			ModTime: fi.ModTime(), S3Key: legacy.Chunks[0].S3Key})
	}
	data, err := legacy.ToJSONCompressed()
	require.NoError(t, err)
	_, err = e.s3.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(e.bucket),
		Key: aws.String("p//uploads/20200101-legacy01/" + manifest.ManifestFileNameGZ), Body: bytes.NewReader(data)})
	require.NoError(t, err)

	require.NoError(t, runSyncCmd(t, e, src, "p"))
	keys := finalManifestKeys(t, e)
	require.Len(t, keys, 2, "the unchanged tree must still get a version of its own: %v", keys)
	for _, k := range keys {
		if id := uploadIDOfManifestKey(k); id != "20200101-legacy01" {
			m, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, "p", id)
			require.NoError(t, err)
			assert.Empty(t, m.PreviousManifestID, "must not chain onto unreachable chunks")
			assert.Equal(t, int64(2), m.TotalFiles)
		}
	}
}
