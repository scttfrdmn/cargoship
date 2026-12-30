//go:build integration

package cmd

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/lifecycle"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// layouts1637 are the bucket and prefix layouts of #1637. A chunk's recorded
// key, "uploads/<id>/shard-0/chunk-0.tar.zst", starts with the prefix
// "uploads" and with the bucket "uploads", and the resolver took it for a key
// already scoped under the prefix or qualified with the bucket: restore,
// verify --deep, delete and prune all looked for the chunk where it isn't. "a/
// uploads" is the nested form, which resolved correctly and must stay so.
var layouts1637 = []struct{ name, bucket, prefix string }{
	{"prefix uploads", "", "uploads"},
	{"prefix a-uploads", "", "a/uploads"},
	{"bucket uploads", "uploads", "p"},
}

// useBucket points e at an emulator bucket called name, emptied first if an
// earlier test left it behind, and removes it with everything in it when the
// test ends. A failed run can leave a multipart upload open, which keeps the
// bucket from being deleted, so the cleanup aborts those too, and it only logs
// what it can't remove: one failure must not fail the next test to use name.
func (e *uploadEmulator) useBucket(t *testing.T, name string) {
	t.Helper()
	ctx := context.Background()
	_, err := e.s3.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String(name)})
	var owned *s3types.BucketAlreadyOwnedByYou
	var exists *s3types.BucketAlreadyExists
	if errors.As(err, &owned) || errors.As(err, &exists) {
		require.NoError(t, emptyBucket(ctx, e.s3, name), "empty bucket %s, left by an earlier test", name)
		err = nil
	}
	require.NoError(t, err)
	e.bucket = name
	t.Cleanup(func() {
		if err := emptyBucket(ctx, e.s3, name); err != nil {
			t.Logf("cleanup: empty bucket %s: %v", name, err)
		}
		if _, err := e.s3.DeleteBucket(ctx, &s3.DeleteBucketInput{Bucket: aws.String(name)}); err != nil {
			t.Logf("cleanup: delete bucket %s: %v", name, err)
		}
	})
}

// emptyBucket aborts every multipart upload in bucket and deletes every
// object. It goes on past a failure and returns the first.
func emptyBucket(ctx context.Context, c *s3.Client, bucket string) error {
	var first error
	keep := func(err error) {
		if first == nil {
			first = err
		}
	}
	mpus := s3.NewListMultipartUploadsPaginator(c, &s3.ListMultipartUploadsInput{Bucket: aws.String(bucket)})
	for mpus.HasMorePages() {
		page, err := mpus.NextPage(ctx)
		if err != nil {
			keep(fmt.Errorf("list multipart uploads: %w", err))
			break
		}
		for _, u := range page.Uploads {
			if _, err := c.AbortMultipartUpload(ctx, &s3.AbortMultipartUploadInput{
				Bucket: aws.String(bucket), Key: u.Key, UploadId: u.UploadId,
			}); err != nil {
				keep(fmt.Errorf("abort the multipart upload of %s: %w", aws.ToString(u.Key), err))
			}
		}
	}
	objects := s3.NewListObjectsV2Paginator(c, &s3.ListObjectsV2Input{Bucket: aws.String(bucket)})
	for objects.HasMorePages() {
		page, err := objects.NextPage(ctx)
		if err != nil {
			keep(fmt.Errorf("list objects: %w", err))
			break
		}
		for _, o := range page.Contents {
			if _, err := c.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(bucket), Key: o.Key}); err != nil {
				keep(fmt.Errorf("delete %s: %w", aws.ToString(o.Key), err))
			}
		}
	}
	return first
}

// emulatorFor returns an emulator whose bucket is called bucket, or has a
// fresh name when bucket is "".
func emulatorFor(t *testing.T, bucket string) *uploadEmulator {
	t.Helper()
	e := newUploadEmulator(t)
	if bucket != "" {
		e.useBucket(t, bucket)
	}
	return e
}

// chunkKeysOf returns the keys among keys that hold chunks.
func chunkKeysOf(keys []string) []string {
	var out []string
	for _, k := range keys {
		if strings.Contains(k, "/shard-") {
			out = append(out, k)
		}
	}
	return out
}

// TestChunkKeys1637_UploadRestoreVerifyDelete pins #1637 for upload: a chunked
// upload to s3://B/uploads (or to any prefix of a bucket named uploads) exited
// 0, and restore failed with HeadObject "uploads/<id>/shard-0/chunk-0.tar.zst"
// 404, because the chunk is at "uploads/uploads/<id>/…". verify --deep
// reported it missing, and delete left it behind.
func TestChunkKeys1637_UploadRestoreVerifyDelete(t *testing.T) {
	files := map[string]string{"a.txt": "cargoship-test 1637 a\n", "d/b.txt": "cargoship-test 1637 b\n"}
	for _, l := range layouts1637 {
		t.Run(l.name, func(t *testing.T) {
			e := emulatorFor(t, l.bucket)
			out, err := runOut(t, NewUploadCmd(), writeSourceTree(t, files), "s3://"+e.bucket+"/"+l.prefix,
				"--region", testRegion, "--ignore-budget", "--direct-upload=false")
			require.NoError(t, err, out)
			ms := e.manifestsUnder(t, l.prefix)
			require.Len(t, ms, 1)
			m := ms[0]
			require.NotEmpty(t, m.Chunks, "the upload must be chunked")
			require.Contains(t, e.keys(t, l.prefix), l.prefix+"/"+m.Chunks[0].S3Key,
				"the uploader writes a chunk at prefix + \"/\" + its recorded key")
			url := "s3://" + e.bucket + "/" + l.prefix + "/uploads/" + m.UploadID

			t.Run("restore --all", func(t *testing.T) {
				dest := t.TempDir()
				out, err := runOut(t, NewRestoreCmd(), url, dest, "--region", testRegion, "--all")
				require.NoError(t, err, out)
				for rel, body := range files {
					got, err := os.ReadFile(filepath.Join(dest, filepath.FromSlash(rel)))
					require.NoError(t, err, "restore output:\n%s", out)
					assert.Equal(t, body, string(got))
				}
			})

			t.Run("verify --deep", func(t *testing.T) {
				out, err := runOut(t, NewVerifyCmd(), url, "--region", testRegion, "--deep")
				require.NoError(t, err, out)
				assert.Contains(t, out, "Deep verification PASS")
			})

			t.Run("delete", func(t *testing.T) {
				out, err := runOut(t, NewDeleteCmd(), url, "--region", testRegion, "--yes")
				require.NoError(t, err, out)
				assert.Empty(t, e.keys(t, l.prefix), "delete left objects behind:\n%s", out)
			})
		})
	}
}

// bigFile is n MiB of a line that names the test, so the file averages over
// sync's 5 MB direct-upload threshold and is packed into chunks.
func bigFile(line string, n int) string {
	return string(bytes.Repeat([]byte(line), n*1024*1024/len(line)))
}

// TestChunkKeys1637_SyncRestorePrune pins #1637 for sync: a sync of large files
// to s3://B/uploads packs them into chunks, and restore --dataset-id, verify
// --deep, dataset prune and delete all resolved those chunks to keys where
// nothing is stored.
func TestChunkKeys1637_SyncRestorePrune(t *testing.T) {
	const line = "cargoship-test 1637 sync ........................................\n"
	for _, l := range layouts1637 {
		t.Run(l.name, func(t *testing.T) {
			e := emulatorFor(t, l.bucket)
			src := writeSourceTree(t, map[string]string{"a.bin": bigFile("v1 "+line, 6)})
			require.NoError(t, e.sync(t, src, l.prefix))
			// v2 replaces a.bin and adds b.bin, so v1's chunk is superseded and
			// prune may delete it.
			want := map[string]string{"a.bin": bigFile("v2 "+line, 6), "b.bin": bigFile("b "+line, 6)}
			later := time.Now().Add(time.Minute)
			for name, body := range want {
				p := filepath.Join(src, name)
				require.NoError(t, os.WriteFile(p, []byte(body), 0o600))
				require.NoError(t, os.Chtimes(p, later, later))
			}
			require.NoError(t, e.sync(t, src, l.prefix))

			vs := deletionTestVersions(t, e, l.prefix)
			require.Len(t, vs, 2)
			v1, v2 := vs[0], vs[1]
			require.NotEmpty(t, v1.Chunks, "v1 must be chunked")
			require.NotEmpty(t, v2.Chunks, "v2 must be chunked")
			ds, err := manifest.DatasetIDOf(context.Background(), v1, nil)
			require.NoError(t, err)
			base := "s3://" + e.bucket + "/" + l.prefix
			restored := func(t *testing.T) {
				t.Helper()
				dest := t.TempDir()
				out, err := runOut(t, NewRestoreCmd(), base, dest, "--dataset-id", ds, "--all", "--region", testRegion)
				require.NoError(t, err, out)
				for name, body := range want {
					got, err := os.ReadFile(filepath.Join(dest, name))
					require.NoError(t, err, "restore output:\n%s", out)
					assert.True(t, string(got) == body, "%s must restore byte-identical", name)
				}
			}

			t.Run("restore --dataset-id", restored)

			t.Run("verify --deep", func(t *testing.T) {
				out, err := runOut(t, NewVerifyCmd(), base+"/uploads/"+v2.UploadID, "--region", testRegion, "--deep")
				require.NoError(t, err, out)
				assert.Contains(t, out, "Deep verification PASS")
			})

			t.Run("dataset prune", func(t *testing.T) {
				v1Chunks := chunkKeysOf(e.keys(t, l.prefix+"/uploads/"+v1.UploadID))
				require.NotEmpty(t, v1Chunks, "v1's chunk is stored under its upload")
				out, err := runOut(t, NewDatasetCmd(), "prune", base, "--dataset-id", ds, "--keep-last", "1",
					"--force", "--region", testRegion)
				require.NoError(t, err, out)
				assert.Empty(t, chunkKeysOf(e.keys(t, l.prefix+"/uploads/"+v1.UploadID)),
					"prune left the pruned version's chunks behind:\n%s", out)
				restored(t)
			})

			t.Run("delete", func(t *testing.T) {
				out, err := runOut(t, NewDeleteCmd(), base+"/uploads/"+v2.UploadID, "--region", testRegion, "--yes")
				require.NoError(t, err, out)
				assert.Empty(t, chunkKeysOf(e.keys(t, l.prefix)), "delete left chunks behind:\n%s", out)
			})
		})
	}
}

// prior1637 is the prefix under which writers before #1637 put objects where
// the resolution of that time named them: it took a key that starts with
// "uploads/" for one already scoped under the prefix "uploads", so the object
// is at the recorded key itself, outside the prefix's uploads/.
const prior1637 = "uploads"

// files1637 is a small source tree.
var files1637 = map[string]string{"a.txt": "cargoship-test 1637 a\n", "d/b.txt": "cargoship-test 1637 b\n"}

// upload1637 uploads files to the prefix prior1637 with args, and returns the
// upload's manifest and URL. It must be the only upload there.
func (e *uploadEmulator) upload1637(t *testing.T, files map[string]string, args ...string) (*manifest.Manifest, string) {
	t.Helper()
	out, err := runOut(t, NewUploadCmd(), append([]string{writeSourceTree(t, files), "s3://" + e.bucket + "/" + prior1637,
		"--region", testRegion, "--ignore-budget"}, args...)...)
	require.NoError(t, err, out)
	ms := e.manifestsUnder(t, prior1637)
	require.Len(t, ms, 1)
	return ms[0], "s3://" + e.bucket + "/" + prior1637 + "/uploads/" + ms[0].UploadID
}

// rekey makes the object m records as key one it records as newKey, stored at
// at: m's files, chunks and shards name newKey, the object moves to at, and m
// is stored again.
func (e *uploadEmulator) rekey(t *testing.T, m *manifest.Manifest, key, newKey, at string) {
	t.Helper()
	ctx := context.Background()
	from := manifest.ResolveObjectKey(m.Prefix, m.Bucket, key)
	_, err := e.s3.CopyObject(ctx, &s3.CopyObjectInput{Bucket: aws.String(e.bucket),
		CopySource: aws.String(e.bucket + "/" + from), Key: aws.String(at)})
	require.NoError(t, err)
	e.deleteKeys(t, from)
	for i := range m.Chunks {
		if m.Chunks[i].S3Key == key {
			m.Chunks[i].S3Key = newKey
		}
	}
	for i := range m.Files {
		if m.Files[i].S3Key == key {
			m.Files[i].S3Key = newKey
		}
	}
	for i := range m.Shards {
		for j := range m.Shards[i].ChunkKeys {
			if m.Shards[i].ChunkKeys[j] == key {
				m.Shards[i].ChunkKeys[j] = newKey
			}
		}
	}
	require.NoError(t, m.UploadToS3(ctx, e.s3, true))
}

// rebalanced1637 makes m's first chunk, under the prefix prior1637, one that
// balance --execute from v0.42.0 until #1637 wrote: named
// "chunk-rebalance-<n>", and stored at the key it records. It returns that key.
func (e *uploadEmulator) rebalanced1637(t *testing.T, m *manifest.Manifest) string {
	t.Helper()
	require.NotEmpty(t, m.Chunks)
	key := m.Chunks[0].S3Key
	newKey := strings.Replace(key, "/chunk-", "/chunk-rebalance-", 1)
	require.NotEqual(t, key, newKey)
	e.rekey(t, m, key, newKey, newKey)
	return newKey
}

// rebalancedAtPrior is rebalanced1637 under any prefix and bucket: m's first
// chunk, read under prefix, is named "chunk-rebalance-<n>" and stored at its
// prior key, where a balance --execute from v0.42.0 until #1637 left it. In
// a bucket named "uploads" that is "<prefix>/<id>/", in no upload root, and
// under the prefix "uploads" the bucket root's uploads/<id>/, which delete
// never deletes from (#2781). It returns that key.
func (e *uploadEmulator) rebalancedAtPrior(t *testing.T, m *manifest.Manifest, prefix string) string {
	t.Helper()
	require.NotEmpty(t, m.Chunks)
	key := m.Chunks[0].S3Key
	newKey := strings.Replace(key, "/chunk-", "/chunk-rebalance-", 1)
	require.NotEqual(t, key, newKey)
	c := *m
	c.Chunks = slices.Clone(m.Chunks)
	c.Chunks[0].S3Key = newKey
	at := manifest.NewObjectKeys(&c, prefix)
	prior, ok := at.PriorObjectKey(at.Key(newKey))
	require.True(t, ok, "%s has a prior key", newKey)
	e.rekey(t, m, key, newKey, prior)
	return prior
}

// rebalancedAtKey makes m's first chunk one that a balance --execute after
// #1637 wrote: named "chunk-rebalance-<n>", and stored at its key. It returns
// that key.
func (e *uploadEmulator) rebalancedAtKey(t *testing.T, m *manifest.Manifest) string {
	t.Helper()
	require.NotEmpty(t, m.Chunks)
	key := m.Chunks[0].S3Key
	newKey := strings.Replace(key, "/chunk-", "/chunk-rebalance-", 1)
	require.NotEqual(t, key, newKey)
	at := manifest.ResolveObjectKey(m.Prefix, m.Bucket, newKey)
	e.rekey(t, m, key, newKey, at)
	return at
}

// directBefore031 makes the file at path of m, a direct upload under the
// prefix prior1637, one that a direct upload before v0.31.0 stored: at
// "<prefix>/<path>", the full key it records, in a manifest of format 2.1,
// the last before v0.31.0. It returns that key.
func (e *uploadEmulator) directBefore031(t *testing.T, m *manifest.Manifest, path string) string {
	t.Helper()
	var key string
	for _, f := range m.Files {
		if strings.TrimPrefix(f.Path, filepath.ToSlash(filepath.Clean(m.SourcePath))+"/") == path {
			key = f.S3Key
		}
	}
	require.NotEmpty(t, key, "no file %s in %s", path, m.UploadID)
	full := strings.TrimSuffix(m.Prefix, "/") + "/" + path
	m.Version = "2.1"
	e.rekey(t, m, key, full, full)
	return full
}

// restoresAll runs restore --all of url with args and checks that every file
// of want comes back byte-identical.
func restoresAll(t *testing.T, url string, want map[string]string, args ...string) {
	t.Helper()
	dest := t.TempDir()
	out, err := runOut(t, NewRestoreCmd(), append([]string{url, dest, "--region", testRegion, "--all"}, args...)...)
	require.NoError(t, err, out)
	for rel, body := range want {
		got, err := os.ReadFile(filepath.Join(dest, filepath.FromSlash(rel)))
		require.NoError(t, err, "restore output:\n%s", out)
		assert.True(t, string(got) == body, "%s must restore byte-identical", rel)
	}
}

// chunkShapedFile is a direct upload's file whose full key under the prefix
// prior1637, as a direct upload before v0.31.0 recorded it, has the shape of a
// relative chunk key: "uploads/d/shard-0/chunk-7.bin".
const chunkShapedFile = "d/shard-0/chunk-7.bin"

// TestChunkKeys1637_DeleteRemovesPriorLocations: an object that a writer
// before #1637 stored where that resolution named it restores (#1637), so
// delete must remove it too. It deleted only the current resolution's key and
// its pre-#1012 twin, left the object billed, and said the upload was gone.
// The same upload copied to the bucket root has its objects at those keys, so
// one is deleted only when the object is not at its current key.
func TestChunkKeys1637_DeleteRemovesPriorLocations(t *testing.T) {
	// #2663 review round 4, finding 5: the prior key is in the root of the
	// bucket root's upload of that ID, outside every root of the prefix,
	// where a planted manifest places it at any such chunk. #2781: that is
	// an upload root, uploads/<id>/, which may hold another dataset's data,
	// as a compacted version's ancestors' roots hold theirs: delete keeps
	// it, flag or not, refuses nothing over it, and lists it as Not deleted,
	// with no command that removes it.
	for _, args := range [][]string{nil, {"--allow-outside-objects"}} {
		t.Run(fmt.Sprintf("a chunk balance wrote %v", args), func(t *testing.T) {
			e := newUploadEmulator(t)
			m, url := e.upload1637(t, files1637, "--direct-upload=false")
			at := e.rebalanced1637(t, m)
			restoresAll(t, url, files1637)

			out, err := runOut(t, NewDeleteCmd(), append([]string{url, "--region", testRegion, "--yes"}, args...)...)
			require.NoError(t, err, out)
			assert.Contains(t, out, "Not deleted:")
			assert.Contains(t, out, "- s3://"+e.bucket+"/"+at+": in s3://"+e.bucket+"/"+manifest.UploadKey("", m.UploadID, ""))
			assert.NotContains(t, out, "aws s3 rm")
			assert.Equal(t, []string{at}, e.keys(t, prior1637), "delete keeps only the chunk at its prior key:\n%s", out)
		})
	}

	// #2653: a full key, <prefix>/<path>, is outside every upload's root,
	// where a planted manifest names any object it likes. The #2781 review,
	// round 1: under the prefix "uploads", uploads/d/shard-0/… is in an
	// upload root of the bucket root's tree, uploads/d/, whatever the
	// segment, which may be another dataset's: delete keeps it, flag or
	// not, refuses nothing over it, and lists it as Not deleted. A full key
	// in no upload root refuses the delete, and goes with consent, as
	// TestDelete_RefusesAManifestNamingObjectsOutsideItsRoots pins.
	for _, args := range [][]string{nil, {"--allow-outside-objects"}} {
		t.Run(fmt.Sprintf("a direct file before v0.31.0 %v", args), func(t *testing.T) {
			e := newUploadEmulator(t)
			files := map[string]string{"a.txt": "cargoship-test 1637 a\n", chunkShapedFile: "cargoship-test 1637 chunk-shaped\n"}
			m, url := e.upload1637(t, files, "--force-direct-upload")
			at := e.directBefore031(t, m, chunkShapedFile)
			restoresAll(t, url, files)

			out, err := runOut(t, NewDeleteCmd(), append([]string{url, "--region", testRegion, "--yes"}, args...)...)
			require.NoError(t, err, out)
			assert.Contains(t, out, "Not deleted:")
			assert.Contains(t, out, "- s3://"+e.bucket+"/"+at+": in s3://"+e.bucket+"/uploads/d/, which may be")
			assert.NotContains(t, out, "aws s3 rm")
			assert.Equal(t, []string{at}, e.keys(t, prior1637), "delete keeps only the file in an upload root:\n%s", out)
		})
	}

	t.Run("the same upload at the bucket root is kept", func(t *testing.T) {
		e := newUploadEmulator(t)
		m, url := e.upload1637(t, files1637, "--direct-upload=false")
		e.rebalancedAtKey(t, m)
		copies := e.copyToRoot(t, m.UploadID)

		out, err := runOut(t, NewDeleteCmd(), url, "--region", testRegion, "--yes")
		require.NoError(t, err, out)
		assert.ElementsMatch(t, copies, e.keys(t, prior1637), "delete must leave the bucket root's copy alone:\n%s", out)
	})

	// A delete that failed partway has removed the upload's chunks and kept its
	// manifest, so the re-run finds none of them at their keys. The objects at
	// their prior keys are then the bucket root's copy's, and they stay.
	t.Run("a re-run keeps the same upload at the bucket root", func(t *testing.T) {
		e := newUploadEmulator(t)
		m, url := e.upload1637(t, files1637, "--direct-upload=false")
		e.rebalancedAtKey(t, m)
		copies := e.copyToRoot(t, m.UploadID)
		e.deleteKeys(t, chunkKeysOf(e.keys(t, prior1637+"/uploads/"+m.UploadID))...)

		out, err := runOut(t, NewDeleteCmd(), url, "--region", testRegion, "--yes")
		require.NoError(t, err, out)
		assert.ElementsMatch(t, copies, e.keys(t, prior1637), "delete must leave the bucket root's copy alone:\n%s", out)
		assert.Contains(t, out, "may be another upload's", "delete says what it kept")
		assert.Contains(t, out, "- uploads/"+m.UploadID+"/shard-0/", "and names it")
	})

	// Only balance --execute from v0.42.0 until #1637 wrote a chunk at its
	// prior key, and only a chunk it made, named "chunk-rebalance-<n>". Any
	// other chunk's prior key holds some other object, and a delete of an
	// upload whose chunk is gone must not take it.
	t.Run("a chunk no balance wrote has no prior key", func(t *testing.T) {
		e := newUploadEmulator(t)
		m, url := e.upload1637(t, files1637, "--direct-upload=false")
		gone := chunkKeysOf(e.keys(t, prior1637+"/uploads/"+m.UploadID))
		require.NotEmpty(t, gone)
		e.deleteKeys(t, gone...)
		other := strings.TrimPrefix(gone[0], prior1637+"/")
		e.putObject(t, other, "cargoship-test 1637 another object\n")

		out, err := runOut(t, NewDeleteCmd(), url, "--region", testRegion, "--yes")
		require.NoError(t, err, out)
		assert.Equal(t, []string{other}, e.keys(t, prior1637), "delete must leave an object it never wrote alone:\n%s", out)
	})
}

// TestChunkKeys1637_DirectBefore031FullKeys: a direct upload before v0.31.0
// recorded each file's full object key, "<prefix>/<path>" (format 2.1 and
// before). Under the prefix "uploads" a file at "d/shard-0/chunk-7.bin" has a
// key shaped like a relative chunk key, which #1637 joins with the prefix, so
// it resolved to the key of the file at "uploads/d/shard-0/chunk-7.bin": a
// restore of the first wrote the second's bytes, and a delete kept one.
func TestChunkKeys1637_DirectBefore031FullKeys(t *testing.T) {
	e := newUploadEmulator(t)
	files := map[string]string{
		chunkShapedFile:              "cargoship-test 1637 the chunk-shaped file\n",
		"uploads/" + chunkShapedFile: "cargoship-test 1637 the file at its resolution\n",
	}
	m, url := e.upload1637(t, files, "--force-direct-upload")
	var full []string
	for path := range files {
		full = append(full, e.directBefore031(t, m, path))
	}
	restoresAll(t, url, files)
	out, err := runOut(t, NewVerifyCmd(), url, "--region", testRegion, "--deep")
	require.NoError(t, err, out)

	// #2653: the file at a full key outside every upload's root refuses
	// the delete, and goes with consent. The #2781 review, round 1: under
	// the prefix "uploads", the chunk-shaped one, uploads/d/shard-0/…, is
	// in an upload root of the bucket root's tree, uploads/d/, which may be
	// another dataset's: delete keeps it, flag or not, and lists it. The
	// other, in the root of the prefix's own tree that holds no manifest,
	// refuses the delete while that root may be a run still storing.
	before := e.keys(t, prior1637)
	out, err = runOut(t, NewDeleteCmd(), url, "--region", testRegion, "--yes")
	require.Error(t, err, out)
	assert.ErrorContains(t, err, "a run may still be storing that upload")
	assert.Equal(t, before, e.keys(t, prior1637), "nothing deleted")
	staleListing(t, nil) // the other's root, which holds no manifest, is quiet
	out, err = runOut(t, NewDeleteCmd(), url, "--region", testRegion, "--yes", "--allow-outside-objects")
	require.NoError(t, err, out)
	kept := prior1637 + "/" + chunkShapedFile
	assert.Contains(t, out, "- s3://"+e.bucket+"/"+kept+": in s3://"+e.bucket+"/uploads/d/, which may be")
	assert.Equal(t, []string{kept}, e.keys(t, prior1637), "delete leaves only the file in an upload root of %v:\n%s",
		full, out)
}

// copyToRoot copies every object of upload id under the prefix prior1637 to
// the bucket root's uploads/<id>/: the same upload, copied to the bucket root,
// with its objects at the keys the resolution before #1637 named for the
// original's. It returns the copies' keys.
func (e *uploadEmulator) copyToRoot(t *testing.T, id string) []string {
	t.Helper()
	from := prior1637 + "/uploads/" + id + "/"
	var copies []string
	for _, k := range e.keys(t, prior1637+"/uploads/"+id) {
		to := "uploads/" + id + "/" + strings.TrimPrefix(k, from)
		_, err := e.s3.CopyObject(context.Background(), &s3.CopyObjectInput{Bucket: aws.String(e.bucket),
			CopySource: aws.String(e.bucket + "/" + k), Key: aws.String(to)})
		require.NoError(t, err)
		copies = append(copies, to)
	}
	require.NotEmpty(t, copies, "upload %s has objects to copy", id)
	return copies
}

// TestChunkKeys1637_PruneKeepsAnotherUploadsObjects: a pruned version whose
// chunk is already gone from its key has an object at the chunk's prior key
// when the same version is copied to the bucket root. That object is the
// copy's, so prune must leave it, as delete does.
func TestChunkKeys1637_PruneKeepsAnotherUploadsObjects(t *testing.T) {
	const line = "cargoship-test 1637 prune copy ..................................\n"
	e := newUploadEmulator(t)
	src := writeSourceTree(t, map[string]string{"a.bin": bigFile("v1 "+line, 6)})
	require.NoError(t, e.sync(t, src, prior1637))
	want := map[string]string{"a.bin": bigFile("v2 "+line, 6), "b.bin": bigFile("b "+line, 6)}
	later := time.Now().Add(time.Minute)
	for name, body := range want {
		p := filepath.Join(src, name)
		require.NoError(t, os.WriteFile(p, []byte(body), 0o600))
		require.NoError(t, os.Chtimes(p, later, later))
	}
	require.NoError(t, e.sync(t, src, prior1637))
	vs := deletionTestVersions(t, e, prior1637)
	require.Len(t, vs, 2)
	v1 := vs[0]
	require.NotEmpty(t, v1.Chunks, "v1 must be chunked")
	e.rebalancedAtKey(t, v1)
	copies := e.copyToRoot(t, v1.UploadID)
	e.deleteKeys(t, chunkKeysOf(e.keys(t, prior1637+"/uploads/"+v1.UploadID))...)
	ds, err := manifest.DatasetIDOf(context.Background(), v1, nil)
	require.NoError(t, err)
	base := "s3://" + e.bucket + "/" + prior1637

	// #2769: the prior key is outside the pruned version's roots, in the
	// root of the copy at the bucket root, whose manifest is stored there:
	// another upload's, which prune never deletes. The #2769 review, round
	// 7, finding 3: so it refuses no prune over it either, as v0.54.0
	// refused none, and lists it as Not deleted, flag or not.
	for _, args := range [][]string{{"--dry-run"}, {"--force"}} {
		out, err := runOut(t, NewDatasetCmd(), append([]string{"prune", base, "--dataset-id", ds, "--keep-last", "1",
			"--region", testRegion}, args...)...)
		require.NoError(t, err, "%v:\n%s", args, out)
		assert.Contains(t, out, "Not deleted: ", "%v: prune says what it kept", args)
		assert.Contains(t, out, "of another upload whose manifest is stored there", "%v", args)
		// The #2769 review, round 8, finding 1: a kept object's line names
		// it and its root, and gives no command that deletes it.
		assert.NotContains(t, out, "aws s3 rm", "%v", args)
		assert.Contains(t, out, "may have been planted by anyone who may write under the prefix", "%v", args)
		assert.ElementsMatch(t, copies, e.keys(t, "uploads/"+v1.UploadID), "%v: prune must leave the bucket root's "+
			"copy alone:\n%s", args, out)
	}
	restoresAll(t, base, want, "--dataset-id", ds)
}

// TestChunkKeys1637_PruneRemovesPriorLocations: dataset prune left a pruned
// version's object behind when a writer before #1637 stored it where that
// resolution named it, as delete did.
func TestChunkKeys1637_PruneRemovesPriorLocations(t *testing.T) {
	const line = "cargoship-test 1637 prune .......................................\n"
	tests := []struct {
		name   string
		v1, v2 map[string]string
		// prior moves one of v1's objects to where a writer before #1637 put
		// it, and returns its key.
		prior func(t *testing.T, e *uploadEmulator, v1 *manifest.Manifest) string
		// atPrior is whether that key is the object's prior key, which the
		// prune's summary counts, rather than its key.
		atPrior bool
		// refused is what prune refuses with, in a dry run too, with nothing
		// changed, unless --allow-outside-objects: #2662, a direct file
		// before v0.31.0 is at <prefix>/<path>, outside every upload's root,
		// where a manifest planted under the prefix can name any object.
		// "" when prune doesn't refuse.
		refused string
		// byHand is set when no flag deletes the object, as one in an upload
		// root: under the prefix "uploads", a balanced chunk's prior key is
		// in the bucket root's uploads/<id>/, which the operator removes by
		// hand once checked (the #2769 review, round 4), as is any key with
		// uploads/<segment>/ in it (round 5, finding 2). Prune refuses no
		// prune over one, flag or not, and lists it as Not deleted (round 7,
		// finding 3).
		byHand bool
		// prefix is the dataset's, prior1637 when "".
		prefix string
	}{
		{
			name:    "a chunk balance wrote",
			atPrior: true,
			byHand:  true,
			v1:      map[string]string{"a.bin": bigFile("v1 "+line, 6)},
			v2:      map[string]string{"a.bin": bigFile("v2 "+line, 6), "b.bin": bigFile("b "+line, 6)},
			prior: func(t *testing.T, e *uploadEmulator, v1 *manifest.Manifest) string {
				require.NotEmpty(t, v1.Chunks, "v1 must be chunked")
				return e.rebalanced1637(t, v1)
			},
		},
		{
			name:    "a direct file before v0.31.0",
			prefix:  "data2769d",
			refused: "before v0.31.0",
			v1:      map[string]string{"keep.txt": "cargoship-test 1637 keep\n", chunkShapedFile: "cargoship-test 1637 v1\n"},
			v2:      map[string]string{"keep.txt": "cargoship-test 1637 keep\n", chunkShapedFile: "cargoship-test 1637 v2\n"},
			prior: func(t *testing.T, e *uploadEmulator, v1 *manifest.Manifest) string {
				require.Empty(t, v1.Chunks, "v1 must be a direct upload")
				return e.directBefore031(t, v1, chunkShapedFile)
			},
		},
		{
			name: "a direct file before v0.31.0 under the prefix uploads",
			// Under the prefix "uploads", its key, uploads/d/shard-0/…, is
			// in an upload root of the bucket root's tree too.
			byHand: true,
			v1:     map[string]string{"keep.txt": "cargoship-test 1637 keep\n", chunkShapedFile: "cargoship-test 1637 v1\n"},
			v2:     map[string]string{"keep.txt": "cargoship-test 1637 keep\n", chunkShapedFile: "cargoship-test 1637 v2\n"},
			prior: func(t *testing.T, e *uploadEmulator, v1 *manifest.Manifest) string {
				require.Empty(t, v1.Chunks, "v1 must be a direct upload")
				return e.directBefore031(t, v1, chunkShapedFile)
			},
		},
		{
			// The #2769 review, round 5, finding 2: under any prefix, a file
			// under a source directory named uploads has uploads/<segment>/
			// in its key, so it is in an upload root, which no flag deletes.
			name:   "a direct file under a directory named uploads",
			prefix: "data2769w",
			byHand: true,
			v1:     map[string]string{"keep.txt": "cargoship-test 2769 keep\n", "web/uploads/logo/x.png": "cargoship-test 2769 v1\n"},
			v2:     map[string]string{"keep.txt": "cargoship-test 2769 keep\n", "web/uploads/logo/x.png": "cargoship-test 2769 v2\n"},
			prior: func(t *testing.T, e *uploadEmulator, v1 *manifest.Manifest) string {
				require.Empty(t, v1.Chunks, "v1 must be a direct upload")
				return e.directBefore031(t, v1, "web/uploads/logo/x.png")
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			prefix := cmp.Or(tt.prefix, prior1637)
			e := newUploadEmulator(t)
			src := writeSourceTree(t, tt.v1)
			require.NoError(t, e.sync(t, src, prefix))
			later := time.Now().Add(time.Minute)
			for name, body := range tt.v2 {
				if tt.v1[name] == body {
					continue
				}
				p := filepath.Join(src, filepath.FromSlash(name))
				require.NoError(t, os.WriteFile(p, []byte(body), 0o600))
				require.NoError(t, os.Chtimes(p, later, later))
			}
			require.NoError(t, e.sync(t, src, prefix))

			vs := deletionTestVersions(t, e, prefix)
			require.Len(t, vs, 2)
			at := tt.prior(t, e, vs[0])
			ds, err := manifest.DatasetIDOf(context.Background(), vs[0], nil)
			require.NoError(t, err)
			base := "s3://" + e.bucket + "/" + prefix
			restoresAll(t, base, tt.v2, "--dataset-id", ds)
			if tt.refused != "" {
				before := e.keys(t, prefix)
				for _, args := range [][]string{{"--dry-run"}, {"--force"}} {
					out, err := runOut(t, NewDatasetCmd(), append([]string{"prune", base, "--dataset-id", ds,
						"--keep-last", "1", "--region", testRegion}, args...)...)
					require.Error(t, err, "%v:\n%s", args, out)
					assert.Equal(t, ExitError, ExitCode(err), "%v", err)
					assert.ErrorContains(t, err, "s3://"+e.bucket+"/"+at)
					assert.ErrorContains(t, err, tt.refused)
					assert.Equal(t, before, e.keys(t, prefix), "%v: nothing written or deleted", args)
				}
				restoresAll(t, base, tt.v2, "--dataset-id", ds)
			}
			var allow []string
			if tt.refused != "" {
				allow = []string{"--allow-outside-objects"}
			}

			out, err := runOut(t, NewDatasetCmd(), append([]string{"prune", base, "--dataset-id", ds, "--keep-last", "1",
				"--dry-run", "--region", testRegion}, allow...)...)
			require.NoError(t, err, out)
			if tt.atPrior {
				assert.Contains(t, out, "(1 may be at an earlier release's key)", "the summary counts the objects at their prior keys")
			} else {
				assert.NotContains(t, out, "earlier release's key")
			}
			switch {
			case tt.byHand:
				assert.Contains(t, out, "Not deleted: 1 object(s)", "the dry run names what no flag takes")
				assert.Contains(t, out, "s3://"+e.bucket+"/"+at+" (")
				assert.NotContains(t, out, "aws s3 rm")
				assert.NotContains(t, out, "Outside: ")
			case tt.refused != "":
				assert.Contains(t, out, "Outside: 1 object(s)", "the dry run names what the flag takes")
				assert.Contains(t, out, "s3://"+e.bucket+"/"+at)
			}

			out, err = runOut(t, NewDatasetCmd(), append([]string{"prune", base, "--dataset-id", ds, "--keep-last", "1",
				"--force", "--region", testRegion}, allow...)...)
			require.NoError(t, err, out)
			if tt.byHand {
				assert.Contains(t, e.keys(t, prefix), at, "no flag deletes it:\n%s", out)
			} else {
				assert.NotContains(t, e.keys(t, prefix), at, "prune left the pruned version's object behind:\n%s", out)
			}
			restoresAll(t, base, tt.v2, "--dataset-id", ds)
		})
	}
}

// TestChunkKeys1637_BalanceReadsAndKeepsPriorLocations: balance --execute
// read a source chunk at its current key and its pre-#1012 twin only, so a
// chunk an earlier balance stored where the resolution before #1637 named it
// failed the source-chunk check. It reads it there.
//
// #3010 review, round 2: and keeps it there once vacated, naming it. Under
// the prefix "uploads" that key is in the bucket root's uploads/<id>/,
// outside the upload's own roots, where another upload, or a dataset's
// compacted version that no manifest there names (#2781), may store an
// object at that key; a planted manifest can name one there. Delete never
// deletes there (#2781), and balance deleted it once nothing referenced it.
func TestChunkKeys1637_BalanceReadsAndKeepsPriorLocations(t *testing.T) {
	e := newUploadEmulator(t)
	prefix, id := balanceUpload(t, e, prior1637, 2, 16*1024, 4, "STANDARD")
	m, err := manifest.DownloadFromS3(context.Background(), e.s3, e.bucket, prefix, id)
	require.NoError(t, err)
	require.Len(t, m.Chunks, 1, "2 files over 4 shards is one chunk, which the rebalance vacates")
	at := e.rebalanced1637(t, m)

	out, err := e.balance(t, prefix, id, nil, "--execute")
	require.NoError(t, err, out)
	assert.Contains(t, e.keys(t, prefix), at, "the vacated chunk is kept where it was read:\n%s", out)
	assert.Contains(t, out, "Warning: left 1 vacated chunk(s) in place, at keys outside this upload's own root")
	assert.Contains(t, out, "- s3://"+e.bucket+"/"+at+"\n", "named")
	assert.Contains(t, out, "aws s3api head-object --bucket "+e.bucket+" --key "+at, "with how to check it")
	out, err = runOut(t, NewVerifyCmd(), "s3://"+e.bucket+"/"+prefix+"/uploads/"+id, "--region", testRegion, "--deep")
	require.NoError(t, err, out)
	assert.Contains(t, out, "Deep verification PASS")
}

// TestChunkKeys1637_BalanceRefusesAnotherUploadsChunk: balance --execute
// reads a source chunk that is gone from its key at its prior key. When the
// same upload is copied to the bucket root, the object there is the copy's,
// so the rebalance must not delete it once it has moved the files out.
//
// #3010 review, round 2, 3: nor move the files out of it. A planted
// manifest's chunk can be read at a prior key in another upload's root, as
// at its key, and the balance wrote that upload's files into this one's new
// chunks. Each key a chunk may be read at is asked about before the
// balance plans (manifest.StoredUploads.Holding): one in the root of an
// upload whose manifest is stored there refuses it.
func TestChunkKeys1637_BalanceRefusesAnotherUploadsChunk(t *testing.T) {
	e := newUploadEmulator(t)
	prefix, id := balanceUpload(t, e, prior1637, 2, 16*1024, 4, "STANDARD")
	m, err := manifest.DownloadFromS3(context.Background(), e.s3, e.bucket, prefix, id)
	require.NoError(t, err)
	e.rebalancedAtKey(t, m)
	copies := e.copyToRoot(t, id)
	e.deleteKeys(t, chunkKeysOf(e.keys(t, prefix+"/uploads/"+id))...)
	before := e.keys(t, prefix+"/uploads/"+id)

	out, err := e.balance(t, prefix, id, nil, "--execute")
	t.Log(out, err)
	require.Error(t, err, out)
	assert.Contains(t, err.Error(), "refusing to balance upload "+id+", so nothing was read or written")
	assert.Contains(t, err.Error(), ": that is in s3://"+e.bucket+"/uploads/"+id+"/, the root of another upload, whose "+
		"manifest is stored there")
	assert.ElementsMatch(t, copies, e.keys(t, "uploads/"+id), "balance must leave the bucket root's copy alone:\n%s", out)
	assert.Equal(t, before, e.keys(t, prefix+"/uploads/"+id), "nothing was written")
}

// TestChunkKeys1637_RestorePreflightTriesEveryLocation: restore's Glacier
// pre-flight looked for a chunk at one other key. For an archive that records
// a prefix with a trailing slash, as a sync before #1012 did, that is the
// pre-#1012 twin, so a chunk a later balance stored where the resolution
// before #1637 named it failed the pre-flight, though the download would have
// found it.
func TestChunkKeys1637_RestorePreflightTriesEveryLocation(t *testing.T) {
	e := newUploadEmulator(t)
	m, url := e.upload1637(t, files1637, "--direct-upload=false")
	m.Prefix = prior1637 + "/"
	e.rebalanced1637(t, m)
	restoresAll(t, url, files1637)
}

// TestChunkKeys1637_TagExistingFindsPriorLocations: lifecycle tag-existing
// tagged each object at its current key only, so it failed on an object a
// writer before #1637 stored where that resolution named it.
//
// #2770: such a key is outside the upload's root, where a planted manifest
// places any object, so tag-existing keeps it untagged, and exits 1. The
// #2777 review, round 3: under the prefix "uploads" it is in an upload's
// root of the bucket root's tree, which no flag tags. Round 8: so it is
// named, and fails nothing, as no flag changes what is done with it.
func TestChunkKeys1637_TagExistingFindsPriorLocations(t *testing.T) {
	tests := []struct {
		name  string
		files map[string]string
		args  []string
		prior func(t *testing.T, e *uploadEmulator, m *manifest.Manifest) string
	}{
		{"a chunk balance wrote", files1637, []string{"--direct-upload=false"},
			func(t *testing.T, e *uploadEmulator, m *manifest.Manifest) string { return e.rebalanced1637(t, m) }},
		{"a direct file before v0.31.0", map[string]string{chunkShapedFile: "cargoship-test 1637 tag\n"}, []string{"--force-direct-upload"},
			func(t *testing.T, e *uploadEmulator, m *manifest.Manifest) string {
				return e.directBefore031(t, m, chunkShapedFile)
			}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			m, _ := e.upload1637(t, tt.files, tt.args...)
			at := tt.prior(t, e, m)

			// #2777 review, round 3: in the upload-shaped root of the
			// prefix's parent, the bucket root's uploads/<id>/, it can't be
			// told from another upload's, so no flag tags it: it is left
			// untransitioned, for the operator to tag by hand once checked.
			for _, args := range [][]string{nil, {"--allow-outside-objects"}} {
				out, err := e.tagExisting(t, prior1637, args...)
				require.NoError(t, err, "%v:\n%s", args, out)
				assert.Contains(t, out, "kept:", "%v", args)
				assert.Contains(t, out, "    s3://"+e.bucket+"/"+at+", ", "%v: it is named", args)
				assert.Contains(t, out, "a genuine chunk a balance --execute before #1637 stored, or file a direct "+
					"upload before v0.31.0 stored", "%v", args)
				assert.Contains(t, out, "tagged by hand once checked", "%v", args)
				assert.Empty(t, e.tags(t, at)[lifecycle.ChunkTagKey], "%v: %s must not be tagged", args, at)
			}
		})
	}
}

// TestChunkKeys1637_TagExistingKeepsOffAnotherUploadsObject: tag-existing
// tags an object that is gone from its key where restore reads it, the first
// of its other keys that holds it. When that is its prior key and the same
// upload is copied to the bucket root, the object there is the copy's, and
// tagging it would put the copy's chunk under this upload's lifecycle rule.
func TestChunkKeys1637_TagExistingKeepsOffAnotherUploadsObject(t *testing.T) {
	e := newUploadEmulator(t)
	m, _ := e.upload1637(t, files1637, "--direct-upload=false")
	e.rebalancedAtKey(t, m)
	copies := e.copyToRoot(t, m.UploadID)
	e.deleteKeys(t, chunkKeysOf(e.keys(t, prior1637+"/uploads/"+m.UploadID))...)

	// #2770: outside the upload's root, in another upload's, so kept
	// untagged, and never tagged with the flag either. The #2777 review,
	// round 8: named, it fails nothing, as no flag changes it.
	out, err := e.tagExisting(t, prior1637)
	require.NoError(t, err, out)
	assert.Contains(t, out, "kept:")
	assert.Contains(t, out, "the root of an upload in another dataset's uploads/ tree")
	assert.Contains(t, out, "it may be that upload's")
	for _, args := range [][]string{nil, {"--allow-outside-objects"}} {
		out, _ = e.tagExisting(t, prior1637, args...)
		for _, k := range chunkKeysOf(copies) {
			assert.Empty(t, e.tags(t, k)[lifecycle.ChunkTagKey], "%v: %s is the copy's, and must not be tagged:\n%s", args, k, out)
		}
	}
	assert.Contains(t, out, "it may be that upload's", "tag-existing says why it didn't tag it")
}
