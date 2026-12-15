//go:build integration

package cmd

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestMigrate_ErrorsAreOnStderr pins #2320: migrate printed the migration's
// errors under "Warnings:" on stdout, as an original archive it kept because
// the archive holds a symbolic link the new upload doesn't store. They are on
// stderr now, under "Errors:".
func TestMigrate_ErrorsAreOnStderr(t *testing.T) {
	e := newUploadEmulator(t)
	const key = "legacy-2320/archive.tar.gz"
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(zw)
	body := "cargoship-test 2320 migrate\n"
	require.NoError(t, tw.WriteHeader(&tar.Header{Name: "data/a.txt", Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(body))}))
	_, err := tw.Write([]byte(body))
	require.NoError(t, err)
	require.NoError(t, tw.WriteHeader(&tar.Header{Name: "data/link", Typeflag: tar.TypeSymlink, Linkname: "a.txt", Mode: 0o777}))
	require.NoError(t, tw.Close())
	require.NoError(t, zw.Close())
	_, err = e.s3.PutObject(context.Background(), &s3.PutObjectInput{
		Bucket: aws.String(e.bucket), Key: aws.String(key), Body: bytes.NewReader(buf.Bytes()),
	})
	require.NoError(t, err)

	var out, errOut bytes.Buffer
	c := NewMigrateCmd()
	c.SetArgs([]string{"s3://" + e.bucket + "/" + key, "s3://" + e.bucket + "/migrated-2320",
		"--region", testRegion, "--quiet", "--temp-dir", t.TempDir(), "--shard-count", "2", "--delete-original"})
	c.SetOut(&out)
	c.SetErr(&errOut)
	c.SilenceUsage, c.SilenceErrors = true, true
	var runErr error
	stdout := captureStdout(t, func() { runErr = c.Execute() })
	stdout += out.String()

	require.Error(t, runErr)
	assert.Contains(t, runErr.Error(), "kept the original archive")
	assert.NotContains(t, stdout, "original archive kept", "an error is not a result")
	assert.NotContains(t, stdout, "Warnings:")
	assert.Contains(t, errOut.String(), "Errors:")
	assert.Contains(t, errOut.String(), "original archive kept: the archive holds 1 symlink(s)")
}

// TestDownload_NotInManifestIsOnStderr pins #2320: download --files printed
// "Warning: file not found in manifest" on stdout, among its results.
func TestDownload_NotInManifestIsOnStderr(t *testing.T) {
	e := newUploadEmulator(t)
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 2320 download a\n"})
	const prefix = "dl-stderr-2320"
	out, err := e.upload(t, src, prefix)
	require.NoError(t, err, out)
	url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + uploadIDFromKeys(t, prefix, e.keys(t, prefix))

	var errOut bytes.Buffer
	c := NewDownloadCmd()
	c.SetArgs([]string{url, t.TempDir(), "--region", testRegion, "--files", "a.txt,missing.txt"})
	c.SetErr(&errOut)
	c.SilenceUsage, c.SilenceErrors = true, true
	var runErr error
	stdout := captureStdout(t, func() { runErr = c.Execute() })

	require.Error(t, runErr)
	assert.NotContains(t, stdout, "not found in manifest")
	assert.Contains(t, errOut.String(), "Warning: file not found in manifest: missing.txt")
}
