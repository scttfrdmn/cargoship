//go:build integration

package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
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

// countGetsOf points the CLI at a proxy in front of next that counts the
// GETs of key in bucket, and returns the count.
func countGetsOf(t *testing.T, next, bucket, key string) *atomic.Int64 {
	t.Helper()
	target, err := url.Parse(next)
	require.NoError(t, err)
	rp := httputil.NewSingleHostReverseProxy(target)
	var n atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/"+bucket+"/"+key) {
			n.Add(1)
		}
		rp.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	t.Setenv("AWS_ENDPOINT_URL", srv.URL)
	cargoconfig.ClearGlobalCache()
	t.Cleanup(cargoconfig.ClearGlobalCache)
	return &n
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
		assert.Contains(t, out, "1 object(s) aren't retrieved or read, as a read of each would be refused", "it says why")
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
		requireReadRefused(t, err, stdout) // #2617: and exits 1, as the restore does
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
	thawA := e.freezeUnderKey(t, d.key, d.objects["a.txt"])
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
	// #2454 review, N3b: the refused object isn't read: no GET is sent for
	// it, and its file fails with the refusal.
	gets := countGetsOf(t, proxy.url, e.bucket, d.objects["a.txt"])
	out, err = runOut(t, newRestoreJobsDownloadCmd(), job.ID)
	require.Error(t, err, out)
	assert.ErrorContains(t, err, "restore refused: ", "the download refuses the file, as the restore would")
	assert.NotContains(t, out+err.Error(), "archival storage class", "not as an object S3 can't read yet")
	assert.Zero(t, gets.Load(), "GETs of the refused object, which isn't retrieved")
	assert.FileExists(t, filepath.Join(dest, "b.txt"), "and restores the one it can read")
	assert.NoFileExists(t, filepath.Join(dest, "a.txt"))
	_, job = onlyJob(t)
	assert.Equal(t, restore.JobStatusReady, job.Status, "the job stays ready")

	// #2454 review, N2: the way past it names is the restore, run again with
	// the flag, not the download, which can't read what wasn't retrieved.
	assert.ErrorContains(t, err, "pass --trust-plaintext-manifest to `cargoship restore`, and run it again as before")
	out, err = runOut(t, NewRestoreCmd(), d.url, dest, "--region", testRegion, "--all", "--skip-existing",
		"--trust-plaintext-manifest")
	require.Error(t, err, out)
	require.Equal(t, ExitPending, ExitCode(err), "%v\n%s", err, out)
	assert.EqualValues(t, 2, proxy.restores.Load(), "it requests the retrieval of the object the first restore left out")
	jobs, err := store.List()
	require.NoError(t, err)
	require.Len(t, jobs, 2)
	again := jobs[0]
	if again.ID == job.ID {
		again = jobs[1]
	}
	assert.Equal(t, []string{d.objects["a.txt"]}, again.ChunkKeys)
	assert.Empty(t, again.RefusedChunkKeys)
	thawA()
	again.Status = restore.JobStatusReady
	require.NoError(t, store.Save(again))
	out, err = runOut(t, newRestoreJobsDownloadCmd(), again.ID)
	require.NoError(t, err, out)
	got, err := os.ReadFile(filepath.Join(dest, "a.txt"))
	require.NoError(t, err)
	assert.Equal(t, "cargoship-test 2148 a, under the key\n", string(got), "the file the first restore refused is restored")
}

// TestRestore_ARefusedChunkAtAnotherKeyIsntRetrieved pins #2148 for an
// object found at another key than the one its manifest resolves to
// (AltKeys), here "<p>//uploads/…", where a release before #1012 stored an
// archive under a prefix typed with a trailing slash (#1105) (#2454 review,
// N3a). The pre-flight leaves it out by the key it was asked for, so it is
// neither priced nor counted, and the read, which finds it there too, fails
// with the refusal and sends no GET for it.
func TestRestore_ARefusedChunkAtAnotherKeyIsntRetrieved(t *testing.T) {
	e := newUploadEmulator(t)
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	ctx := context.Background()
	const prefix = "alt-refused-2148"
	d := e.newDowngraded2148(t, prefix, map[string]string{"a.txt": "cargoship-test 2148 a, at another key\n"})
	primary := d.objects["a.txt"]
	alt, ok := manifest.LegacySlashedKey(prefix, primary)
	require.True(t, ok)
	got, err := e.s3.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(primary)})
	require.NoError(t, err)
	body, err := io.ReadAll(got.Body)
	require.NoError(t, err)
	require.NoError(t, got.Body.Close())
	_, err = e.s3.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(alt),
		Body: bytes.NewReader(body), StorageClass: s3types.StorageClassGlacier,
		ServerSideEncryption: s3types.ServerSideEncryptionAwsKms, SSEKMSKeyId: aws.String(d.key)})
	require.NoError(t, err)
	_, err = e.s3.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(primary)})
	require.NoError(t, err)
	proxy := newGlacierProxy(t)
	gets := countGetsOf(t, proxy.url, e.bucket, alt)

	c := NewRestoreCmd()
	c.SetArgs([]string{d.url, t.TempDir(), "--region", testRegion, "--all", "--dry-run", "--json"})
	c.SetOut(io.Discard)
	c.SetErr(io.Discard)
	c.SilenceUsage = true
	stdout := captureStdout(t, func() { err = c.Execute() })
	requireReadRefused(t, err, stdout) // #2617
	var dry struct {
		Chunks  int `json:"chunks"`
		Refused []struct {
			Key string `json:"key"`
		} `json:"refused_chunks"`
	}
	require.NoError(t, json.Unmarshal([]byte(stdout), &dry), stdout)
	require.Len(t, dry.Refused, 1, stdout)
	assert.Equal(t, alt, dry.Refused[0].Key, "named where it was found")
	assert.Zero(t, dry.Chunks, "and not counted by the key it was asked for")

	dest := t.TempDir()
	out, err := runOut(t, NewRestoreCmd(), d.url, dest, "--region", testRegion, "--all")
	require.Error(t, err, out)
	assert.Equal(t, ExitError, ExitCode(err), "refused, not pending: %v\n%s", err, out)
	assert.ErrorContains(t, err, "restore refused: ")
	assert.Zero(t, proxy.restores.Load(), "RestoreObject requests sent")
	assert.Zero(t, gets.Load(), "GETs of the refused object at the other key")
	assert.NoFileExists(t, filepath.Join(dest, "a.txt"))
}

// TestRestore_DoesntRetrieveTheChunksOfAManifestSealedUnderAnotherKey pins
// #2148 for an encrypted manifest the guard refuses by the key it is sealed
// under (#2300), as a read judges it (#2454 review, N3c): v2 resealed under
// another key than the dataset's. Its archived chunks aren't retrieved, until
// --trust-manifest-key names that key and the dataset's: since #2415 a
// change of key is trusted only when both keys are, so trusting the one it
// is sealed under alone retrieves nothing either. The chunks are under the
// KMS key, so the guard judges them with check, by the sealed manifest's key
// (sealedVerdict), not with checkSealed, which judges data outside KMS
// (#2454 re-review, R1); a read of data outside KMS is pinned by
// TestManifestStorageGuard_JudgesEncryptedVersionsByTheirKey.
func TestRestore_DoesntRetrieveTheChunksOfAManifestSealedUnderAnotherKey(t *testing.T) {
	e := newUploadEmulator(t)
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	key, other := e.newKey(t), e.newKey(t)
	const prefix = "resealed-retrieval-2148"
	_, v2 := encryptedDataset2300(t, e, prefix, key)
	forged := *v2
	e.sealUnder(t, &forged, other)
	var data []string
	for _, k := range e.keys(t, prefix) {
		if strings.Contains(k, "/uploads/") && !strings.Contains(filepath.Base(k), "manifest") {
			data = append(data, k)
		}
	}
	require.NotEmpty(t, data)
	e.freezeUnderKey(t, key, data...)
	proxy := newGlacierProxy(t)
	t.Setenv("AWS_ENDPOINT_URL", proxy.url)
	url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + v2.UploadID

	out, err := runOut(t, NewRestoreCmd(), url, t.TempDir(), "--region", testRegion, "--all")
	require.Error(t, err, out)
	assert.Equal(t, ExitError, ExitCode(err), "refused, not pending: %v\n%s", err, out)
	assert.ErrorIs(t, err, manifest.ErrManifestKeyNotTrusted)
	assert.ErrorContains(t, err, "--trust-manifest-key")
	assert.Zero(t, proxy.restores.Load(), "RestoreObject requests sent (each is a billed retrieval)")
	assert.Contains(t, out, "object(s) aren't retrieved or read, as a read of each would be refused")

	out, err = runOut(t, NewRestoreCmd(), url, t.TempDir(), "--region", testRegion, "--all", "--trust-manifest-key", other)
	require.Error(t, err, out)
	assert.Equal(t, ExitError, ExitCode(err), "a change of key takes both keys (#2415): %v\n%s", err, out)
	assert.ErrorIs(t, err, manifest.ErrManifestKeyNotTrusted)
	assert.Zero(t, proxy.restores.Load(), "RestoreObject requests sent with one key of the change trusted")

	out, err = runOut(t, NewRestoreCmd(), url, t.TempDir(), "--region", testRegion, "--all", "--trust-manifest-key", other,
		"--trust-manifest-key", key)
	require.Error(t, err, out)
	assert.Equal(t, ExitPending, ExitCode(err), "%v\n%s", err, out)
	assert.EqualValues(t, len(data), proxy.restores.Load(), "trusted, each is retrieved as before")
}
