//go:build integration

package cmd

import (
	"bytes"
	"context"
	"crypto/rand"
	"fmt"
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

// TestResume_SendsAgainADirectFileStoredOverAtItsSize_2700 pins #2700. A
// resume skipped a direct file whose object S3 listed at its recorded size,
// whatever bytes the object held. One stored over since at that size, as a
// resume stopped before it saved its progress leaves when it sent the file
// again (a file changed, then put back), kept the other bytes: the resume
// exited 0, and the upload it completed named an object that held them,
// which only verify --deep and a restore found. The entry records the ETag
// of the PUT that stored the object now, and the resume sends again a file
// whose object S3 lists at another, and says so.
func TestResume_SendsAgainADirectFileStoredOverAtItsSize_2700(t *testing.T) {
	e := newUploadEmulator(t)
	prefix := fmt.Sprintf("resume-2700-%d", time.Now().UnixNano())
	id := fmt.Sprintf("20261221-%016x", time.Now().UnixNano())
	src := rewriteSource(t, 20)
	e.interruptedDirectUpload(t, src, prefix, id)

	ctx := context.Background()
	partial, err := manifest.DownloadPartialManifestFromS3(ctx, e.s3, e.bucket, prefix, id)
	require.NoError(t, err)
	stored := storedChecksummedEntry(t, partial)
	path := filepath.FromSlash(stored.Path)
	own, err := os.ReadFile(path)
	require.NoError(t, err)

	// Store other bytes over the file's object, at its size.
	key := storedObjectKey(t, e, prefix, filepath.Base(path))
	other := make([]byte, len(own))
	_, err = rand.Read(other)
	require.NoError(t, err)
	_, err = e.s3.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(key),
		Body: bytes.NewReader(other)})
	require.NoError(t, err)

	var out string
	stderr := captureStderr(t, func() { out, err = runResumeCmd(t, id) })
	require.NoError(t, err, stderr+out)
	assert.Contains(t, stderr, "something stored over it since; this run stores the file again", "the resume says so")
	assert.Contains(t, stderr, "(#2700)")

	url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + id
	out, err = runRootCaptured(t, "", "verify", url, "--deep", "--region", testRegion)
	require.NoError(t, err, "verify --deep passes the completed upload: %s", out)

	dest := t.TempDir()
	out, err = runOut(t, NewRestoreCmd(), url, dest, "--all", "--region", testRegion)
	require.NoError(t, err, out)
	got := restoredFile(t, dest, filepath.Base(path))
	assert.True(t, bytes.Equal(own, got), "the restore returned the bytes stored over the file's object, not its own")
}

// storedObjectKey is the key of the object under prefix whose name is name.
func storedObjectKey(t *testing.T, e *uploadEmulator, prefix, name string) string {
	t.Helper()
	list, err := e.s3.ListObjectsV2(context.Background(), &s3.ListObjectsV2Input{Bucket: aws.String(e.bucket),
		Prefix: aws.String(prefix + "/")})
	require.NoError(t, err)
	for _, o := range list.Contents {
		if strings.HasSuffix(aws.ToString(o.Key), "/"+name) {
			return aws.ToString(o.Key)
		}
	}
	t.Fatalf("no object named %s under %s", name, prefix)
	return ""
}
