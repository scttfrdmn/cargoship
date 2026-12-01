//go:build integration

package cmd

import (
	"bytes"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestUploadSummary_NamesTheManifestItWrote pins #1300: upload's success
// summary always printed .../manifest.json.gz, but --encrypt-manifest writes
// manifest.encrypted.json.gz, so the "Manifest:" line named an object that
// does not exist.
func TestUploadSummary_NamesTheManifestItWrote(t *testing.T) {
	e := newUploadEmulator(t) // skips without the emulator: this needs KMS
	key := e.newKey(t)
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 1300 a\n", "d/b.txt": "cargoship-test 1300 b\n"})

	for _, tc := range []struct {
		name, prefix string
		args         []string
		want         string
	}{
		{"plaintext manifest", "sum-plain", nil, manifest.ManifestFileNameGZ},
		{"encrypted manifest", "sum-enc", []string{"--kms-key-id", key, "--encrypt-manifest"}, manifest.EncryptedManifestFileNameGZ},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := append([]string{src, "s3://" + e.bucket + "/" + tc.prefix, "--region", testRegion, "--ignore-budget"}, tc.args...)
			out, err := runOut(t, NewUploadCmd(), args...)
			require.NoError(t, err, out)
			id := uploadIDFromKeys(t, tc.prefix, e.keys(t, tc.prefix))
			wantKey := tc.prefix + "/uploads/" + id + "/" + tc.want
			assert.Contains(t, e.keys(t, tc.prefix), wantKey, "the manifest the summary should name")
			assert.Contains(t, out, "Manifest:          s3://"+e.bucket+"/"+wantKey+"\n", out)
		})
	}
}

// listJSON is the `list --json` document as a script reads it. It is declared
// here, not borrowed from the command, so the test pins the wire format.
type listJSON struct {
	UploadID   string `json:"upload_id"`
	Bucket     string `json:"bucket"`
	Prefix     string `json:"prefix"`
	TotalFiles int64  `json:"total_files"`
	TotalBytes int64  `json:"total_bytes"`
	Pattern    string `json:"pattern"`
	Files      []struct {
		Path    string    `json:"path"`
		Size    int64     `json:"size"`
		ModTime time.Time `json:"mod_time"`
		S3Key   string    `json:"s3_key"`
	} `json:"files"`
}

// TestList_JSON pins #1300: list had no --json, unlike info and dataset list.
// stdout is one JSON document; the progress line goes to stderr.
func TestList_JSON(t *testing.T) {
	e := newUploadEmulator(t)
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 1300 a\n", "d/b.log": "cargoship-test 1300 bb\n"})
	_, err := e.upload(t, src, "list-json")
	require.NoError(t, err)
	id := uploadIDFromKeys(t, "list-json", e.keys(t, "list-json"))
	url := "s3://" + e.bucket + "/list-json/uploads/" + id

	run := func(t *testing.T, args ...string) (stdout, cobraOut, cobraErr string) {
		t.Helper()
		var outBuf, errBuf bytes.Buffer
		c := NewListCmd()
		c.SetArgs(append([]string{url, "--region", testRegion, "--json"}, args...))
		c.SetOut(&outBuf)
		c.SetErr(&errBuf)
		c.SilenceUsage = true
		var runErr error
		stdout = captureStdout(t, func() { runErr = c.Execute() })
		require.NoError(t, runErr, stdout+outBuf.String()+errBuf.String())
		return stdout, outBuf.String(), errBuf.String()
	}

	t.Run("all files", func(t *testing.T) {
		stdout, out, errOut := run(t)
		assert.Empty(t, stdout, "nothing but the JSON document may reach stdout")
		assert.Contains(t, errOut, "Downloading manifest", "the progress line goes to stderr")

		var got listJSON
		require.NoError(t, json.Unmarshal([]byte(out), &got), out)
		assert.Equal(t, id, got.UploadID)
		assert.Equal(t, e.bucket, got.Bucket)
		assert.Equal(t, "list-json", got.Prefix)
		assert.Equal(t, int64(2), got.TotalFiles)
		assert.Empty(t, got.Pattern)
		require.Len(t, got.Files, 2)
		var bytesSum int64
		for _, f := range got.Files {
			assert.NotEmpty(t, f.Path)
			assert.NotEmpty(t, f.S3Key)
			assert.False(t, f.ModTime.IsZero())
			bytesSum += f.Size
		}
		assert.Equal(t, got.TotalBytes, bytesSum)

		// The field names are the contract; pin them.
		var raw map[string]json.RawMessage
		require.NoError(t, json.Unmarshal([]byte(out), &raw))
		for _, k := range []string{"upload_id", "bucket", "prefix", "created_at", "total_files", "total_bytes",
			"compressed_bytes", "chunks", "shards", "files"} {
			assert.Contains(t, raw, k)
		}
	})

	t.Run("pattern", func(t *testing.T) {
		_, out, _ := run(t, "--pattern", "*.log")
		var got listJSON
		require.NoError(t, json.Unmarshal([]byte(out), &got), out)
		assert.Equal(t, "*.log", got.Pattern)
		require.Len(t, got.Files, 1)
		assert.Contains(t, got.Files[0].Path, "b.log")
		assert.Equal(t, int64(2), got.TotalFiles, "total_files is the upload's, not the match count")
	})
}
