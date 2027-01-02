//go:build integration

package cmd

import (
	"bytes"
	"context"
	"io"
	"slices"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// recordKey2844 stores upload id's plaintext manifest under prefix again,
// under KMS key under, as it is but recording its data under KMS key
// records: what anyone who may store objects in the bucket and use under can
// store. The guard trusts a plaintext manifest stored under a KMS key
// without comparing that key with the one its content records (#2844).
func (e *uploadEmulator) recordKey2844(t *testing.T, prefix, id, under, records string) {
	t.Helper()
	m, err := manifest.DownloadFromS3(context.Background(), e.s3, e.bucket, prefix, id)
	require.NoError(t, err)
	require.NotNil(t, m.Encryption)
	enc := *m.Encryption
	enc.DataKMSKeyID = records
	m.Encryption = &enc
	body, err := m.ToJSONCompressed()
	require.NoError(t, err)
	_, err = e.s3.PutObject(context.Background(), &s3.PutObjectInput{Bucket: aws.String(e.bucket),
		Key: aws.String(manifest.UploadKey(prefix, id, manifest.ManifestFileNameGZ)), Body: bytes.NewReader(body),
		ServerSideEncryption: s3types.ServerSideEncryptionAwsKms, SSEKMSKeyId: aws.String(under)})
	require.NoError(t, err)
}

// keyedHead2844 syncs a source under prefix with --kms-key-id key, twice,
// and returns the source and the newer version, whose data and plaintext
// manifest are under key, as it records.
func (e *uploadEmulator) keyedHead2844(t *testing.T, prefix, key string) (string, *manifest.Manifest) {
	t.Helper()
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 2844 a\n", "b.txt": "cargoship-test 2844 b\n"})
	require.NoError(t, e.sync(t, src, prefix, "--kms-key-id", key))
	touchFile(t, src, "c.txt", "cargoship-test 2844 c\n", time.Now().Add(-time.Hour))
	require.NoError(t, e.sync(t, src, prefix, "--kms-key-id", key))
	ms := e.manifestsUnder(t, prefix)
	require.Len(t, ms, 2)
	slices.SortFunc(ms, func(a, b *manifest.Manifest) int { return a.VersionOrdinal - b.VersionOrdinal })
	require.Equal(t, key, ms[1].Encryption.DataKMSKeyID)
	return src, ms[1]
}

// TestWriters_NameOnlyAKeyTheDataIsShownUnder pins #2844. A sync, an
// `upload --incremental` or a resume that would store the next version of a
// dataset under a KMS key without one is refused, and the refusal named the
// key the version's manifest content records as the one to pass. The guard
// trusts a plaintext manifest stored under a KMS key K without comparing K
// with that key, so a manifest stored under K recording R, a key its writer
// chose, gets past it, and an operator who passed the key named stored the
// next version's data under R with their own credentials. A refusal now names
// that key only where the guard showed the data stored under it, and
// otherwise says to pass the key the data is stored under, naming none.
func TestWriters_NameOnlyAKeyTheDataIsShownUnder(t *testing.T) {
	e := newUploadEmulator(t)
	k, r := e.newKey(t), e.newKey(t)

	t.Run("sync, genuine", func(t *testing.T) {
		const prefix = "named-key-2844-sync-genuine"
		src, _ := e.keyedHead2844(t, prefix, k)
		before := e.keys(t, prefix)
		touchFile(t, src, "d.txt", "cargoship-test 2844 d\n", time.Now().Add(-time.Hour))
		out, err := runOut(t, NewSyncCmd(), src, "s3://"+e.bucket+"/"+prefix, "--region", testRegion)
		require.Error(t, err, out)
		assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
		assert.ErrorContains(t, err, "stored its data under KMS key "+k, "the data is shown under the key it records")
		assert.ElementsMatch(t, before, e.keys(t, prefix), "nothing is stored")
	})
	t.Run("sync, a manifest recording another key", func(t *testing.T) {
		const prefix = "named-key-2844-sync-planted"
		src, head := e.keyedHead2844(t, prefix, k)
		e.recordKey2844(t, prefix, head.UploadID, k, r)
		before := e.keys(t, prefix)
		touchFile(t, src, "d.txt", "cargoship-test 2844 d\n", time.Now().Add(-time.Hour))
		out, err := runOut(t, NewSyncCmd(), src, "s3://"+e.bucket+"/"+prefix, "--region", testRegion)
		require.Error(t, err, out)
		assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
		assert.NotContains(t, err.Error(), r, "the key the manifest's writer chose isn't named")
		assert.ErrorContains(t, err, "the key its data is stored under")
		assert.ElementsMatch(t, before, e.keys(t, prefix), "nothing is stored")
	})
	t.Run("upload --incremental, a manifest recording another key", func(t *testing.T) {
		const prefix = "named-key-2844-incremental"
		src, head := e.keyedHead2844(t, prefix, k)
		e.recordKey2844(t, prefix, head.UploadID, k, r)
		before := e.keys(t, prefix)
		touchFile(t, src, "d.txt", "cargoship-test 2844 d\n", time.Now().Add(-time.Hour))
		out, err := e.upload(t, src, prefix, "--incremental", "--prev-manifest", e.prevManifestFile(t, prefix, head.UploadID))
		require.Error(t, err, out)
		assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
		assert.NotContains(t, err.Error(), r, "the key the manifest's writer chose isn't named")
		assert.ErrorContains(t, err, "the key its data is stored under")
		assert.ElementsMatch(t, before, e.keys(t, prefix), "nothing is stored")
	})
	t.Run("upload --resume of a completed upload, a manifest recording another key", func(t *testing.T) {
		const prefix = "named-key-2844-resume"
		src, id := encryptedCompleted(t, e, prefix, k, false)
		e.recordKey2844(t, prefix, id, k, r)
		newTonight(t, src)
		before := e.keys(t, prefix)
		out, err := e.upload(t, src, prefix, "--resume", "--direct-upload=false")
		require.Error(t, err, out)
		assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
		assert.NotContains(t, err.Error(), r, "the key the final manifest's writer chose isn't named")
		assert.ErrorContains(t, err, "the key its data is stored under")
		assert.ElementsMatch(t, before, e.keys(t, prefix), "nothing is stored")
	})
	// The #2846 review: a completed upload unchanged since, which this
	// machine has no resume state of, is checked against the key its final
	// manifest records, which the refusal named as the one to resume with.
	t.Run("create upload --resume of an unchanged completed upload with no local state", func(t *testing.T) {
		const prefix = "named-key-2844-create-unchanged"
		src, id := encryptedCompleted(t, e, prefix, k, false)
		require.NoError(t, resume.DeleteStateNoting(id, resume.NotesTo(io.Discard)), "as `cargoship resume clean` does, or another host")
		e.recordKey2844(t, prefix, id, k, r)
		before := e.keys(t, prefix)
		out, err := e.createUpload(t, src, "--prefix", prefix, "--resume", "--upload-id", id, "--kms-key-id", e.newKey(t))
		require.Error(t, err, out)
		assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
		assert.NotContains(t, err.Error(), r, "the key the final manifest's writer chose isn't named")
		assert.ErrorContains(t, err, "resume it with the key it was started with")
		assert.ElementsMatch(t, before, e.keys(t, prefix), "nothing is stored")
	})
}
