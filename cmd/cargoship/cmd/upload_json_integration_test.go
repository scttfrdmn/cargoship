//go:build integration

package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// runJSONCmd runs c with args and --json in-process and decodes what it wrote
// to its out writer, which must be one JSON object.
func runJSONCmd(t *testing.T, c *cobra.Command, args ...string) (uploadResult, error) {
	t.Helper()
	var out, errb bytes.Buffer
	c.SetArgs(append(args, "--region", testRegion, "--json"))
	c.SetOut(&out)
	c.SetErr(&errb)
	c.SilenceUsage = true
	var err error
	stderr := captureStderr(t, func() { err = c.Execute() })
	var r uploadResult
	require.NoError(t, json.Unmarshal(out.Bytes(), &r), "stdout is not one JSON object:\n%s\nstderr:\n%s%s", out.String(), errb.String(), stderr)
	return r, err
}

// TestUploadJSON_Emulator pins #1279 in-process: upload --json reports the
// upload it wrote, and the manifest it names exists.
func TestUploadJSON_Emulator(t *testing.T) {
	e := newUploadEmulator(t)
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test json a\n", "d/b.txt": "cargoship-test json b\n"})
	var wantLinks int64
	if runtime.GOOS != "windows" {
		require.NoError(t, os.Symlink("a.txt", filepath.Join(src, "link")))
		wantLinks = 1
	}

	for _, tc := range []struct {
		name   string
		args   []string
		direct bool
	}{
		{name: "direct", direct: true},
		{name: "chunked", args: []string{"--direct-upload=false"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prefix := "json-" + tc.name
			r, err := runJSONCmd(t, NewUploadCmd(), append([]string{src, "s3://" + e.bucket + "/" + prefix, "--ignore-budget"}, tc.args...)...)
			require.NoError(t, err)
			assert.Equal(t, e.bucket, r.Bucket)
			assert.Equal(t, prefix, r.Prefix)
			assert.Equal(t, uploadIDFromKeys(t, prefix, e.keys(t, prefix)), r.UploadID)
			assert.Equal(t, prefix+"/uploads/"+r.UploadID+"/manifest.json.gz", r.ManifestKey)
			_, herr := e.s3.HeadObject(context.Background(), &s3.HeadObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(r.ManifestKey)})
			require.NoError(t, herr, "the manifest_key the result names doesn't exist")
			assert.Equal(t, int64(2), r.Files)
			assert.Equal(t, tc.direct, r.Direct)
			if tc.direct {
				assert.Zero(t, r.Chunks)
			} else {
				assert.Positive(t, r.Chunks)
			}
			assert.Equal(t, "STANDARD", r.StorageClass)
			assert.Equal(t, wantLinks, r.Skipped.Symlinks)
		})
	}
}

// TestSyncJSON_Emulator pins #1279 for sync in-process: the dataset and
// version it wrote, and the unchanged case.
func TestSyncJSON_Emulator(t *testing.T) {
	e := newUploadEmulator(t)
	src := writeSourceTree(t, map[string]string{"one.txt": "cargoship-test sync json one\n"})
	dest := "s3://" + e.bucket + "/ds"

	v1, err := runJSONCmd(t, NewSyncCmd(), src, dest, "--ignore-budget")
	require.NoError(t, err)
	assert.NotEmpty(t, v1.UploadID)
	assert.Equal(t, v1.UploadID, v1.DatasetID, "a first sync starts a dataset of its own")
	assert.Equal(t, 1, v1.Version)

	require.NoError(t, os.WriteFile(filepath.Join(src, "two.txt"), []byte("cargoship-test sync json two\n"), 0o600))
	v2, err := runJSONCmd(t, NewSyncCmd(), src, dest, "--ignore-budget")
	require.NoError(t, err)
	assert.Equal(t, v1.DatasetID, v2.DatasetID)
	assert.Equal(t, 2, v2.Version)
	assert.Equal(t, v1.UploadID, v2.PreviousUploadID)
	assert.Equal(t, int64(1), v2.Files, "an incremental sync's manifest records the changed file")

	same, err := runJSONCmd(t, NewSyncCmd(), src, dest, "--ignore-budget")
	require.NoError(t, err)
	assert.True(t, same.Unchanged)
	assert.Empty(t, same.UploadID)
	assert.Equal(t, v1.DatasetID, same.DatasetID)
	assert.Equal(t, 2, same.Version)

	dry, err := runJSONCmd(t, NewSyncCmd(), writeSourceTree(t, map[string]string{"x.txt": "cargoship-test dry\n"}), "s3://"+e.bucket+"/dry", "--dry-run")
	require.NoError(t, err)
	assert.True(t, dry.DryRun)
	assert.Equal(t, int64(1), dry.Files)
	assert.Empty(t, dry.UploadID)
}
