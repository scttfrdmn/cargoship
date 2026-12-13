//go:build integration

package cmd

import (
	"bytes"
	"context"
	"io"
	"path/filepath"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/restore"
)

// freezeUnderKey is freeze for objects under the KMS key key: each is
// rewritten in GLACIER and, by thaw, in STANDARD, under the same key, so a
// read of it still finds its data under the key (#1560).
func (e *uploadEmulator) freezeUnderKey(t *testing.T, key string, keys ...string) (thaw func()) {
	t.Helper()
	ctx := context.Background()
	bodies := make(map[string][]byte, len(keys))
	put := func(k string, sc s3types.StorageClass) {
		_, err := e.s3.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(k),
			Body: bytes.NewReader(bodies[k]), StorageClass: sc,
			ServerSideEncryption: s3types.ServerSideEncryptionAwsKms, SSEKMSKeyId: aws.String(key)})
		require.NoError(t, err)
	}
	for _, k := range keys {
		out, err := e.s3.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(k)})
		require.NoError(t, err)
		require.Equal(t, s3types.ServerSideEncryptionAwsKms, out.ServerSideEncryption, "%s is under the key", k)
		bodies[k], err = io.ReadAll(out.Body)
		require.NoError(t, err)
		require.NoError(t, out.Body.Close())
		put(k, s3types.StorageClassGlacier)
	}
	return func() {
		for _, k := range keys {
			put(k, s3types.StorageClassStandard)
		}
	}
}

// TestRestoreJobsDownload_TrustPlaintextManifest pins #2214: a Glacier
// restore with --trust-plaintext-manifest saved its job without the flag,
// though it records --allow-relocated and --allow-mixed-roots, so `restore
// jobs download` refused the manifest again and left the job ready: the
// download had to be given the flag a second time. The job keeps it now,
// and its download applies it.
func TestRestoreJobsDownload_TrustPlaintextManifest(t *testing.T) {
	e := newUploadEmulator(t)              // KMS: skips without the emulator
	t.Setenv("XDG_DATA_HOME", t.TempDir()) // the job store, this test's alone
	key := e.newKey(t)
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 2214 a\n"})
	const prefix = "trust-plaintext-job-2214"
	_, err := e.upload(t, src, prefix, "--kms-key-id", key, "--encrypt-manifest")
	require.NoError(t, err)
	id := uploadIDFromKeys(t, prefix, e.keys(t, prefix))
	url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + id
	e.plantPlaintextManifest(t, prefix, id, "")
	chunks := chunkKeysOf(e.keys(t, prefix+"/uploads/"+id))
	require.NotEmpty(t, chunks)
	thaw := e.freezeUnderKey(t, key, chunks...)
	proxy := newGlacierProxy(t) // answers RestoreObject, which the emulator doesn't model
	t.Setenv("AWS_ENDPOINT_URL", proxy.url)

	dest := t.TempDir()
	out, err := runOut(t, NewRestoreCmd(), url, dest, "--region", testRegion, "--all", "--trust-plaintext-manifest")
	require.Error(t, err, out)
	require.Equal(t, ExitPending, ExitCode(err), "%v\n%s", err, out)
	require.Positive(t, proxy.restores.Load(), "the retrieval is requested")

	thaw()
	store, job := onlyJob(t)
	job.Status = restore.JobStatusReady
	require.NoError(t, store.Save(job))
	out, err = runOut(t, newRestoreJobsDownloadCmd(), job.ID)
	require.NoError(t, err, "the download repeats the restore, --trust-plaintext-manifest included:\n%s", out)
	assert.Contains(t, out, "trusted on request", "it says it read the manifest on request")
	_, job = onlyJob(t)
	assert.Equal(t, restore.JobStatusComplete, job.Status)
	assert.FileExists(t, filepath.Join(dest, "a.txt"))
}
