//go:build integration

package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strconv"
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

// inClass rewrites each of keys in storage class sc, outside KMS.
func (e *uploadEmulator) inClass(t *testing.T, sc s3types.StorageClass, keys ...string) {
	t.Helper()
	ctx := context.Background()
	for _, k := range keys {
		out, err := e.s3.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(k)})
		require.NoError(t, err)
		body, err := io.ReadAll(out.Body)
		require.NoError(t, err)
		require.NoError(t, out.Body.Close())
		_, err = e.s3.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(k),
			Body: bytes.NewReader(body), StorageClass: sc})
		require.NoError(t, err)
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

// dryRunCost2458 is the retrieval cost a --json dry run of the restore of
// url, with args, estimates.
func dryRunCost2458(t *testing.T, url string, args ...string) float64 {
	t.Helper()
	c := NewRestoreCmd()
	c.SetArgs(append([]string{url, t.TempDir(), "--region", testRegion, "--all", "--dry-run", "--json"}, args...))
	c.SetOut(io.Discard)
	c.SetErr(io.Discard)
	c.SilenceUsage = true
	var err error
	stdout := captureStdout(t, func() { err = c.Execute() })
	require.NoError(t, err, stdout)
	var got struct {
		RetrievalCost float64 `json:"retrieval_cost_usd"`
	}
	require.NoError(t, json.Unmarshal([]byte(stdout), &got), stdout)
	return got.RetrievalCost
}

// TestRestoreJobsDownload_DoesntReadABilledChunkWhoseReadIsRefused pins
// #2458 for a restore that saves a job: its GLACIER_IR object, whose read is
// refused, was one of the job's chunks, priced in its estimate, and its
// download read it, then refused it. The job records it as refused now, and
// its download sends no GET for it.
//
// #2465 review, N1: a download given the flag read it, unpriced: under a
// --max-restore-cost between the restore's price with the object and
// without it, the restore saved the job, and the download spent past the
// cap it had approved. The download doesn't read it now either: its file
// fails, with the way past, the restore run again with the flag, which
// prices it and applies the cap. That restore, with nothing archived left
// to retrieve, restores it at once and saves no job (N2).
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

	without, with := dryRunCost2458(t, d.url), dryRunCost2458(t, d.url, "--trust-plaintext-manifest")
	require.Greater(t, with, without, "a's read is priced when it is trusted")
	limit := strconv.FormatFloat((without+with)/2, 'g', -1, 64)
	out, err := runOut(t, NewRestoreCmd(), d.url, t.TempDir(), "--region", testRegion, "--all",
		"--trust-plaintext-manifest", "--max-restore-cost", limit)
	require.Error(t, err, out)
	require.ErrorContains(t, err, "exceeds --max-restore-cost", "the cap is under the trusted restore's price")
	require.Zero(t, proxy.restores.Load())

	dest := t.TempDir()
	out, err = runOut(t, NewRestoreCmd(), d.url, dest, "--region", testRegion, "--all", "--max-restore-cost", limit)
	require.Error(t, err, out)
	require.Equal(t, ExitPending, ExitCode(err), "the untrusted restore is under the cap: %v\n%s", err, out)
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
	assert.ErrorContains(t, err, "and restores them, or, when some are archived, requests their retrieval and saves a new job",
		"a new job only when there is something to retrieve (#2465 review, N2)")

	_, job = onlyJob(t)
	require.Equal(t, restore.JobStatusReady, job.Status)
	out, err = runOut(t, newRestoreJobsDownloadCmd(), job.ID, "--trust-plaintext-manifest", "--skip-existing")
	assert.Error(t, err, out)
	assert.Zero(t, gets.Load(), "a download given the flag doesn't read what its restore didn't price")
	assert.NoFileExists(t, filepath.Join(dest, "a.txt"))
	assert.Contains(t, out, "The restore didn't price 1 object(s) S3 bills each GB read of: "+d.objects["a.txt"]+
		". This download doesn't read them")
	assert.Contains(t, out, "run `cargoship restore` again as before, with any flag this download was given, which prices "+
		"them and applies --max-restore-cost")
	assert.ErrorContains(t, err, "the restore that saved this job didn't price its read", "the file fails, and says why")
	_, job = onlyJob(t)
	assert.Equal(t, restore.JobStatusFailed, job.Status, "as when a file of an archived object it left out fails")

	out, err = runOut(t, NewRestoreCmd(), d.url, dest, "--region", testRegion, "--all", "--skip-existing",
		"--trust-plaintext-manifest")
	require.NoError(t, err, out)
	got, err := os.ReadFile(filepath.Join(dest, "a.txt"))
	require.NoError(t, err)
	assert.Equal(t, bodyA, string(got), "the restore given the flag reads it")
	assert.Positive(t, gets.Load())
	jobs, err := store.List()
	require.NoError(t, err)
	assert.Len(t, jobs, 1, "with nothing to retrieve, it saves no new job")
}

// TestRestoreJobsDownload_JudgesEachChunkByItsClassNow pins #2465 review,
// N3: a job's download judged again only the objects its restore left out.
// c.txt's object, under the KMS key, was in STANDARD when the restore ran,
// so it was neither judged nor priced, and was moved to GLACIER_IR before
// the download, as a lifecycle rule moves one. The download sent a GET for
// it, then refused it, and one given the flag read it, unpriced. The
// download judges each object it reads by its HEAD now, before any GET. A
// read the restore priced, of d.txt's object in GLACIER_IR outside KMS, is
// read as before, and so is c's for a job saved before v0.54.0, which
// records no classes.
func TestRestoreJobsDownload_JudgesEachChunkByItsClassNow(t *testing.T) {
	e := newUploadEmulator(t)
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	const bodyC = "cargoship-test 2458 c, STANDARD under the key, then GLACIER_IR\n"
	d := e.newDowngraded2148(t, "job-class-now-2458", map[string]string{
		"b.txt": "cargoship-test 2458 b, in GLACIER outside KMS\n",
		"c.txt": bodyC,
		"d.txt": "cargoship-test 2458 d, in GLACIER_IR outside KMS\n",
	})
	thaw := e.freeze(t, d.objects["b.txt"]) // rewritten outside KMS
	e.inClass(t, s3types.StorageClassGlacierIr, d.objects["d.txt"])
	proxy := newGlacierProxy(t)
	t.Setenv("AWS_ENDPOINT_URL", proxy.url)

	dest := t.TempDir()
	out, err := runOut(t, NewRestoreCmd(), d.url, dest, "--region", testRegion, "--all")
	require.Error(t, err, out)
	require.Equal(t, ExitPending, ExitCode(err), "%v\n%s", err, out)
	store, job := onlyJob(t)
	require.ElementsMatch(t, []string{d.objects["b.txt"], d.objects["c.txt"], d.objects["d.txt"]}, job.ChunkKeys,
		"c's read isn't billed, so it isn't judged, and d's is read")

	e.inClassUnderKey(t, d.key, s3types.StorageClassGlacierIr, d.objects["c.txt"])
	thaw()
	job.Status = restore.JobStatusReady
	require.NoError(t, store.Save(job))
	gets := countGetsOf(t, proxy.url, e.bucket, d.objects["c.txt"])
	out, err = runOut(t, newRestoreJobsDownloadCmd(), job.ID)
	require.Error(t, err, out)
	assert.ErrorContains(t, err, "restore refused: ")
	assert.Zero(t, gets.Load(), "GETs of c, refused by its class now")
	assert.FileExists(t, filepath.Join(dest, "b.txt"))
	assert.FileExists(t, filepath.Join(dest, "d.txt"), "a read the restore priced is read")
	assert.NoFileExists(t, filepath.Join(dest, "c.txt"))

	out, err = runOut(t, newRestoreJobsDownloadCmd(), job.ID, "--trust-plaintext-manifest", "--skip-existing")
	assert.Error(t, err, out)
	assert.Zero(t, gets.Load(), "nor read, given the flag: the restore priced it in STANDARD")
	assert.NoFileExists(t, filepath.Join(dest, "c.txt"))
	assert.Contains(t, out, "The restore didn't price 1 object(s) S3 bills each GB read of: "+d.objects["c.txt"])

	_, job = onlyJob(t)
	job.ReadClasses, job.Status = nil, restore.JobStatusReady // as a job saved before v0.54.0
	require.NoError(t, store.Save(job))
	out, err = runOut(t, newRestoreJobsDownloadCmd(), job.ID, "--trust-plaintext-manifest", "--skip-existing")
	require.NoError(t, err, out)
	got, err := os.ReadFile(filepath.Join(dest, "c.txt"))
	require.NoError(t, err)
	assert.Equal(t, bodyC, string(got), "a job that records no classes reads as before")
}
