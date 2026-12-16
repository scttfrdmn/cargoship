//go:build integration

package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/restore"
)

// inClassUnderKey rewrites each of keys in storage class sc, under the KMS
// key key, so a read of it still finds its data under the key (#1560).
func (e *uploadEmulator) inClassUnderKey(t *testing.T, key string, sc s3types.StorageClass, keys ...string) {
	t.Helper()
	ctx := context.Background()
	for _, k := range keys {
		out, err := e.s3.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(k)})
		require.NoError(t, err)
		require.Equal(t, s3types.ServerSideEncryptionAwsKms, out.ServerSideEncryption, "%s is under the key", k)
		body, err := io.ReadAll(out.Body)
		require.NoError(t, err)
		require.NoError(t, out.Body.Close())
		_, err = e.s3.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(k),
			Body: bytes.NewReader(body), StorageClass: sc,
			ServerSideEncryption: s3types.ServerSideEncryptionAwsKms, SSEKMSKeyId: aws.String(key)})
		require.NoError(t, err)
		head, err := e.s3.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(k)})
		require.NoError(t, err)
		require.Equal(t, sc, head.StorageClass, "%s is in %s", k, sc)
	}
}

// TestRestore_DoesntReadABilledChunkWhoseReadIsRefused pins #2458: the
// pre-flight judged only archived objects (#2148), so one in GLACIER_IR or
// an IA class, readable at once but billed for each GB read, was priced,
// counted against --max-restore-cost, and read, and its read refused only
// then. It is judged by its HEAD now, as an archived one is, and left out of
// the estimate and the cap, and no GET is sent for it.
func TestRestore_DoesntReadABilledChunkWhoseReadIsRefused(t *testing.T) {
	e := newUploadEmulator(t) // KMS: skips without the emulator
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	const body = "cargoship-test 2458 a, in GLACIER_IR under the key\n"
	d := e.newDowngraded2148(t, "refused-billed-read-2458", map[string]string{"a.txt": body})
	e.inClassUnderKey(t, d.key, s3types.StorageClassGlacierIr, d.objects["a.txt"])
	gets := countGetsOf(t, substrateURL, e.bucket, d.objects["a.txt"])

	t.Run("dry run", func(t *testing.T) {
		c := NewRestoreCmd()
		c.SetArgs([]string{d.url, t.TempDir(), "--region", testRegion, "--all", "--dry-run", "--json"})
		c.SetOut(io.Discard)
		c.SetErr(io.Discard)
		c.SilenceUsage = true
		var err error
		stdout := captureStdout(t, func() { err = c.Execute() })
		require.NoError(t, err, stdout)
		var got struct {
			Chunks        int     `json:"chunks"`
			RetrievalCost float64 `json:"retrieval_cost_usd"`
			Refused       []struct {
				Key    string `json:"key"`
				Reason string `json:"reason"`
			} `json:"refused_chunks"`
		}
		require.NoError(t, json.Unmarshal([]byte(stdout), &got), stdout)
		assert.Zero(t, got.Chunks, "the refused object isn't counted")
		assert.Zero(t, got.RetrievalCost, "nor priced")
		require.Len(t, got.Refused, 1, stdout)
		assert.Equal(t, d.objects["a.txt"], got.Refused[0].Key)
		assert.Contains(t, got.Refused[0].Reason, "plaintext manifest")
	})

	t.Run("refused", func(t *testing.T) {
		gets.Store(0)
		dest := t.TempDir()
		out, err := runOut(t, NewRestoreCmd(), d.url, dest, "--region", testRegion, "--all")
		require.Error(t, err, out)
		assert.Equal(t, ExitError, ExitCode(err), "%v\n%s", err, out)
		assert.ErrorContains(t, err, "restore refused: ")
		assert.Contains(t, out, "1 object(s) aren't retrieved or read, as a read of each would be refused", "it says why")
		assert.Contains(t, out, d.objects["a.txt"], "and names the object")
		assert.Zero(t, gets.Load(), "GETs of the refused object (each GB read is billed)")
		assert.NoFileExists(t, filepath.Join(dest, "a.txt"))
	})

	t.Run("under a cap only its read would exceed", func(t *testing.T) {
		gets.Store(0)
		out, err := runOut(t, NewRestoreCmd(), d.url, t.TempDir(), "--region", testRegion, "--all",
			"--max-restore-cost", "1e-12")
		require.Error(t, err, out)
		assert.NotContains(t, err.Error(), "exceeds --max-restore-cost", "the refused object isn't counted against the cap")
		assert.ErrorContains(t, err, "restore refused: ")
		assert.Zero(t, gets.Load())
	})

	t.Run("trusted on request", func(t *testing.T) {
		gets.Store(0)
		dest := t.TempDir()
		out, err := runOut(t, NewRestoreCmd(), d.url, dest, "--region", testRegion, "--all", "--trust-plaintext-manifest")
		require.NoError(t, err, out)
		got, err := os.ReadFile(filepath.Join(dest, "a.txt"))
		require.NoError(t, err)
		assert.Equal(t, body, string(got), "a read the restore trusts is read as before")
		assert.Positive(t, gets.Load())
	})
}

// TestRestoreJobsDownload_DoesntReadABilledChunkWhoseReadIsRefused pins
// #2458 for a restore that saves a job: its GLACIER_IR object, whose read is
// refused, was one of the job's chunks, priced in its estimate, and its
// download read it, then refused it. The job records it as refused now, and
// its download sends no GET for it. A download given the flag reads it, and
// says the restore didn't price that read.
func TestRestoreJobsDownload_DoesntReadABilledChunkWhoseReadIsRefused(t *testing.T) {
	e := newUploadEmulator(t)
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	const bodyA = "cargoship-test 2458 a, in GLACIER_IR under the key\n"
	d := e.newDowngraded2148(t, "job-billed-read-2458", map[string]string{
		"a.txt": bodyA,
		"b.txt": "cargoship-test 2458 b, in GLACIER outside KMS\n",
	})
	e.inClassUnderKey(t, d.key, s3types.StorageClassGlacierIr, d.objects["a.txt"])
	thaw := e.freeze(t, d.objects["b.txt"]) // rewritten outside KMS
	proxy := newGlacierProxy(t)
	t.Setenv("AWS_ENDPOINT_URL", proxy.url)

	dest := t.TempDir()
	out, err := runOut(t, NewRestoreCmd(), d.url, dest, "--region", testRegion, "--all")
	require.Error(t, err, out)
	require.Equal(t, ExitPending, ExitCode(err), "%v\n%s", err, out)
	assert.EqualValues(t, 1, proxy.restores.Load(), "the archived object the restore can read is retrieved")
	store, job := onlyJob(t)
	assert.Equal(t, []string{d.objects["b.txt"]}, job.ChunkKeys, "the job's chunks leave out the refused object")
	assert.Equal(t, []string{d.objects["a.txt"]}, job.RefusedChunkKeys, "and record it")

	thaw()
	job.Status = restore.JobStatusReady
	require.NoError(t, store.Save(job))
	gets := countGetsOf(t, proxy.url, e.bucket, d.objects["a.txt"])
	out, err = runOut(t, newRestoreJobsDownloadCmd(), job.ID)
	require.Error(t, err, out)
	assert.ErrorContains(t, err, "restore refused: ")
	assert.Zero(t, gets.Load(), "GETs of the refused object (each GB read is billed)")
	assert.FileExists(t, filepath.Join(dest, "b.txt"), "and restores the one it can read")
	assert.NoFileExists(t, filepath.Join(dest, "a.txt"))
	assert.ErrorContains(t, err, "pass --trust-plaintext-manifest to `cargoship restore`, and run it again as before")

	_, job = onlyJob(t)
	require.Equal(t, restore.JobStatusReady, job.Status)
	out, err = runOut(t, newRestoreJobsDownloadCmd(), job.ID, "--trust-plaintext-manifest", "--skip-existing")
	require.NoError(t, err, out)
	assert.Contains(t, out, "The restore didn't price 1 object(s) S3 bills each GB read of, as their reads would be refused: "+
		d.objects["a.txt"], "a download given the flag says the read it pays for wasn't priced")
	got, err := os.ReadFile(filepath.Join(dest, "a.txt"))
	require.NoError(t, err)
	assert.Equal(t, bodyA, string(got))
	assert.Positive(t, gets.Load())
}
