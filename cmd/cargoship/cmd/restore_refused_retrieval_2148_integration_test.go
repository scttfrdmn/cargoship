//go:build integration

package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/restore"
)

// downgraded2148 is a direct upload, each file its own object under a KMS
// key, whose manifest was replaced with a plaintext one stored outside KMS:
// the downgrade #1560's read guard refuses.
type downgraded2148 struct {
	url, key string
	// objects maps each file's name to its data object's key, and paths to
	// the path its manifest records.
	objects, paths map[string]string
}

// newDowngraded2148 uploads files as downgraded2148 describes, under prefix.
func (e *uploadEmulator) newDowngraded2148(t *testing.T, prefix string, files map[string]string) downgraded2148 {
	t.Helper()
	ctx := context.Background()
	d := downgraded2148{key: e.newKey(t), objects: map[string]string{}, paths: map[string]string{}}
	out, err := e.upload(t, writeSourceTree(t, files), prefix, "--kms-key-id", d.key)
	require.NoError(t, err, out)
	id := uploadIDFromKeys(t, prefix, e.keys(t, prefix))
	d.url = "s3://" + e.bucket + "/" + prefix + "/uploads/" + id
	e.plantPlaintextManifest(t, prefix, id, "")

	m, err := manifest.DownloadFromS3WithDecryption(ctx, e.s3, e.kms, e.bucket, prefix, id)
	require.NoError(t, err)
	require.True(t, m.IsDirectUpload(), "a small tree goes direct, one object per file")
	for _, f := range m.Files {
		d.paths[filepath.Base(f.Path)] = f.Path
	}
	for _, k := range e.keys(t, prefix+"/uploads/"+id) {
		if strings.Contains(filepath.Base(k), "manifest") {
			continue
		}
		got, err := e.s3.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(k)})
		require.NoError(t, err)
		body, err := io.ReadAll(got.Body)
		require.NoError(t, err)
		require.NoError(t, got.Body.Close())
		for name, want := range files {
			if bytes.Equal(body, []byte(want)) {
				d.objects[name] = k
			}
		}
	}
	require.Len(t, d.objects, len(files), "each file's object: %v", d.objects)
	return d
}

// TestRestore_DoesntRetrieveAChunkWhoseReadIsRefused pins #2148: the read
// guard (#1560) refused a read of data under a KMS key through a plaintext
// manifest only when the restore read it. For data in Glacier that was after
// the restore had requested its retrieval, and paid for it, and waited on it
// or saved a job. The pre-flight judges each archived object by its HEAD now,
// through the guard the restore reads with, and leaves out of the retrieval,
// and the estimate, each one whose read would be refused.
func TestRestore_DoesntRetrieveAChunkWhoseReadIsRefused(t *testing.T) {
	e := newUploadEmulator(t) // KMS: skips without the emulator
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	d := e.newDowngraded2148(t, "refused-retrieval-2148", map[string]string{"a.txt": "cargoship-test 2148 a\n"})
	e.freezeUnderKey(t, d.key, d.objects["a.txt"])
	proxy := newGlacierProxy(t) // answers RestoreObject, which the emulator doesn't model
	t.Setenv("AWS_ENDPOINT_URL", proxy.url)

	t.Run("refused", func(t *testing.T) {
		proxy.restores.Store(0)
		dest := t.TempDir()
		out, err := runOut(t, NewRestoreCmd(), d.url, dest, "--region", testRegion, "--all")
		require.Error(t, err, out)
		assert.Equal(t, ExitError, ExitCode(err), "refused, not pending: %v\n%s", err, out)
		assert.Zero(t, proxy.restores.Load(), "RestoreObject requests sent (each is a billed retrieval)")
		assert.ErrorContains(t, err, "restore refused: ")
		assert.ErrorContains(t, err, "--trust-plaintext-manifest", "and the way past")
		assert.Contains(t, out, "1 archived object(s) aren't retrieved, as a read of each would be refused", "it says why")
		assert.Contains(t, out, d.objects["a.txt"], "and names the object")
		assert.NoFileExists(t, filepath.Join(dest, "a.txt"))
		store, err := restore.NewDefaultStore()
		require.NoError(t, err)
		jobs, err := store.List()
		require.NoError(t, err)
		assert.Empty(t, jobs, "no job is saved: nothing is left to retrieve")
	})

	t.Run("dry run", func(t *testing.T) {
		proxy.restores.Store(0)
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
		assert.Zero(t, proxy.restores.Load())
	})

	t.Run("trusted on request", func(t *testing.T) {
		proxy.restores.Store(0)
		out, err := runOut(t, NewRestoreCmd(), d.url, t.TempDir(), "--region", testRegion, "--all", "--trust-plaintext-manifest")
		require.Error(t, err, out)
		assert.Equal(t, ExitPending, ExitCode(err), "%v\n%s", err, out)
		assert.EqualValues(t, 1, proxy.restores.Load(), "a read the restore trusts is retrieved as before")
	})
}

// TestRestore_AMixedRestoreRetrievesWhatItCanRead pins #2148 for a restore
// some of whose objects the guard refuses: one under the KMS key, which a
// plaintext manifest decides, and one outside KMS, which shows nothing of
// the manifest and is read (#1560). Only the second is retrieved and saved
// with the job; the job records the first, and its download fails that
// file with the guard's refusal, as the restore would, and restores the
// other.
func TestRestore_AMixedRestoreRetrievesWhatItCanRead(t *testing.T) {
	e := newUploadEmulator(t)
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	d := e.newDowngraded2148(t, "mixed-retrieval-2148", map[string]string{
		"a.txt": "cargoship-test 2148 a, under the key\n",
		"b.txt": "cargoship-test 2148 b, outside KMS\n",
	})
	e.freezeUnderKey(t, d.key, d.objects["a.txt"])
	thaw := e.freeze(t, d.objects["b.txt"]) // rewritten outside KMS
	proxy := newGlacierProxy(t)
	t.Setenv("AWS_ENDPOINT_URL", proxy.url)

	dest := t.TempDir()
	out, err := runOut(t, NewRestoreCmd(), d.url, dest, "--region", testRegion, "--all")
	require.Error(t, err, out)
	require.Equal(t, ExitPending, ExitCode(err), "%v\n%s", err, out)
	assert.EqualValues(t, 1, proxy.restores.Load(), "only the object the restore can read is retrieved")
	assert.Contains(t, out, d.objects["a.txt"], "the refused object is named")
	store, job := onlyJob(t)
	assert.Equal(t, []string{d.objects["b.txt"]}, job.ChunkKeys, "the job waits on the retrieved object alone")
	saved, err := json.Marshal(job)
	require.NoError(t, err)
	var fields map[string]any
	require.NoError(t, json.Unmarshal(saved, &fields))
	assert.Equal(t, []any{d.objects["a.txt"]}, fields["refused_chunk_keys"], "and records the refused one")

	thaw()
	job.Status = restore.JobStatusReady
	require.NoError(t, store.Save(job))
	out, err = runOut(t, newRestoreJobsDownloadCmd(), job.ID)
	require.Error(t, err, out)
	assert.ErrorContains(t, err, "restore refused: ", "the download refuses the file, as the restore would")
	assert.NotContains(t, out+err.Error(), "archival storage class", "not as an object S3 can't read yet")
	assert.FileExists(t, filepath.Join(dest, "b.txt"), "and restores the one it can read")
	assert.NoFileExists(t, filepath.Join(dest, "a.txt"))
	_, job = onlyJob(t)
	assert.Equal(t, restore.JobStatusReady, job.Status, "the job stays ready, for a download that trusts the manifest")
}
