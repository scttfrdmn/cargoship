//go:build integration

package cmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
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

// TestChunkKeys1637_DeleteLeavesTheKeysBefore1637Alone: the keys the
// resolution before #1637 named for an upload under the prefix "uploads"
// are the bucket root's uploads/<id>/, where the same upload copied to the
// bucket root has its objects. A delete reads and removes each object at
// its key only since #3168, so it leaves that copy alone, whether the
// upload's own chunks are there or gone.
func TestChunkKeys1637_DeleteLeavesTheKeysBefore1637Alone(t *testing.T) {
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
	// the keys before #1637 are the bucket root's copy's, and they stay.
	t.Run("a re-run keeps the same upload at the bucket root", func(t *testing.T) {
		e := newUploadEmulator(t)
		m, url := e.upload1637(t, files1637, "--direct-upload=false")
		e.rebalancedAtKey(t, m)
		copies := e.copyToRoot(t, m.UploadID)
		e.deleteKeys(t, chunkKeysOf(e.keys(t, prior1637+"/uploads/"+m.UploadID))...)

		out, err := runOut(t, NewDeleteCmd(), url, "--region", testRegion, "--yes")
		require.NoError(t, err, out)
		assert.ElementsMatch(t, copies, e.keys(t, prior1637), "delete must leave the bucket root's copy alone:\n%s", out)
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
// chunk is already gone from its key has an object at the chunk's key
// before #1637 when the same version is copied to the bucket root. That
// object is the copy's, so prune must leave it, as delete does: since #3168
// it reads and deletes each object at its key only.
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

	// #2769: the key before #1637 is outside the pruned version's roots, in
	// the root of the copy at the bucket root, whose manifest is stored
	// there: another upload's, which prune never deletes.
	for _, args := range [][]string{{"--dry-run"}, {"--force"}} {
		out, err := runOut(t, NewDatasetCmd(), append([]string{"prune", base, "--dataset-id", ds, "--keep-last", "1",
			"--region", testRegion}, args...)...)
		require.NoError(t, err, "%v:\n%s", args, out)
		assert.NotContains(t, out, "aws s3 rm", "%v", args)
		assert.ElementsMatch(t, copies, e.keys(t, "uploads/"+v1.UploadID), "%v: prune must leave the bucket root's "+
			"copy alone:\n%s", args, out)
	}
	restoresAll(t, base, want, "--dataset-id", ds)
}

// TestChunkKeys1637_BalanceRefusesAnotherUploadsChunk: balance --execute
// read a source chunk that is gone from its key at its key before #1637.
// When the same upload is copied to the bucket root, the object there is
// the copy's, so the rebalance must neither move the files out of it nor
// delete it (#3010 review, round 2, 3). Since #3168 a balance reads each
// chunk at its key only: one gone from there fails it, with nothing
// written, and the copy left alone.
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
	assert.Contains(t, err.Error(), prior1637+"/uploads/"+id+"/shard-0/chunk-rebalance-", "the chunk, at its key")
	assert.ElementsMatch(t, copies, e.keys(t, "uploads/"+id), "balance must leave the bucket root's copy alone:\n%s", out)
	assert.Equal(t, before, e.keys(t, prefix+"/uploads/"+id), "nothing was written")
}

// TestChunkKeys1637_TagExistingKeepsOffAnotherUploadsObject: tag-existing
// tagged an object that is gone from its key where restore read it, the
// first of its other keys that held it. When that was its key before #1637
// and the same upload is copied to the bucket root, the object there is the
// copy's, and tagging it would put the copy's chunk under this upload's
// lifecycle rule. Since #3168 it tags each object at its key only: one gone
// from there fails it, and the copy is never tagged, flag or not.
func TestChunkKeys1637_TagExistingKeepsOffAnotherUploadsObject(t *testing.T) {
	e := newUploadEmulator(t)
	m, _ := e.upload1637(t, files1637, "--direct-upload=false")
	e.rebalancedAtKey(t, m)
	copies := e.copyToRoot(t, m.UploadID)
	e.deleteKeys(t, chunkKeysOf(e.keys(t, prior1637+"/uploads/"+m.UploadID))...)

	for _, args := range [][]string{nil, {"--allow-outside-objects"}} {
		out, err := e.tagExisting(t, prior1637, args...)
		require.Error(t, err, "%v: the chunk is gone from its key:\n%s", args, out)
		assert.ErrorContains(t, err, "could not be tagged", "%v", args)
		for _, k := range chunkKeysOf(copies) {
			assert.Empty(t, e.tags(t, k)[lifecycle.ChunkTagKey], "%v: %s is the copy's, and must not be tagged:\n%s", args, k, out)
		}
	}
}
