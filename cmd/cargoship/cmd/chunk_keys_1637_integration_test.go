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

// useBucket points e at a new emulator bucket called name and removes it,
// with everything in it, when the test ends.
func (e *uploadEmulator) useBucket(t *testing.T, name string) {
	t.Helper()
	ctx := context.Background()
	_, err := e.s3.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String(name)})
	require.NoError(t, err)
	e.bucket = name
	t.Cleanup(func() {
		p := s3.NewListObjectsV2Paginator(e.s3, &s3.ListObjectsV2Input{Bucket: aws.String(name)})
		for p.HasMorePages() {
			page, err := p.NextPage(ctx)
			if !assert.NoError(t, err, "list bucket %s for cleanup", name) {
				return
			}
			for _, o := range page.Contents {
				_, err := e.s3.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(name), Key: o.Key})
				assert.NoError(t, err, "delete %s", aws.ToString(o.Key))
			}
		}
		_, err := e.s3.DeleteBucket(ctx, &s3.DeleteBucketInput{Bucket: aws.String(name)})
		assert.NoError(t, err, "delete bucket %s", name)
	})
}

// emulatorFor returns an emulator for layout l: its own bucket when l names
// one, else a fresh one.
func emulatorFor(t *testing.T, bucket string) *uploadEmulator {
	t.Helper()
	e := newUploadEmulator(t)
	if bucket != "" {
		e.useBucket(t, bucket)
	}
	return e
}

// chunkKeysOf returns the object keys under prefix that hold chunks.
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
