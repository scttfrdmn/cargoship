//go:build integration

package cmd

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"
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

// TestQuiet_DropsTheManifestLine pins the last item of #1300: under --quiet,
// upload, sync, create upload and migrate still printed "✅ Manifest
// uploaded: …" (or "✅ Encrypted manifest uploaded: …"). It was kept because
// dvc-cargoship before v0.47.0 read the upload ID from it; the plugin reads
// `upload --json` since #1295, and so should scripts. Without --quiet the line
// still prints.
func TestQuiet_DropsTheManifestLine(t *testing.T) {
	e := newUploadEmulator(t) // skips without the emulator: this needs KMS
	key := e.newKey(t)
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 1300 quiet a\n", "d/b.txt": "cargoship-test 1300 quiet b\n"})
	const legacy = "legacy/quiet-1300.tar.gz"
	putLegacyArchive(t, e, legacy, migrateSource("quiet-1300"))

	// Each command's arguments up to the flags under test, writing to prefix.
	upload := func(p string) []string { return []string{src, "s3://" + e.bucket + "/" + p, "--ignore-budget"} }
	create := func(p string) []string { return []string{src, "--bucket", e.bucket, "--prefix", p} }
	migrate := func(p string) []string {
		return []string{"s3://" + e.bucket + "/" + legacy, "s3://" + e.bucket + "/" + p, "--ignore-budget",
			"--temp-dir", t.TempDir(), "--shard-count", "2"}
	}
	for _, tc := range []struct {
		name     string
		prefix   string
		cmd      func() *cobra.Command
		base     func(prefix string) []string
		args     []string // the flags under test
		manifest string   // the final manifest's file name
		wantLine int      // how many manifest lines to expect
	}{
		{"upload", "q-up", NewUploadCmd, upload, nil, manifest.ManifestFileNameGZ, 1},
		{"upload quiet", "q-up-quiet", NewUploadCmd, upload, []string{"--quiet"}, manifest.ManifestFileNameGZ, 0},
		{"upload encrypted manifest", "q-up-enc", NewUploadCmd, upload,
			[]string{"--kms-key-id", key, "--encrypt-manifest"}, manifest.EncryptedManifestFileNameGZ, 1},
		{"upload encrypted manifest quiet", "q-up-enc-quiet", NewUploadCmd, upload,
			[]string{"--kms-key-id", key, "--encrypt-manifest", "--quiet"}, manifest.EncryptedManifestFileNameGZ, 0},
		{"upload json quiet", "q-up-json-quiet", NewUploadCmd, upload, []string{"--json", "--quiet"}, manifest.ManifestFileNameGZ, 0},
		{"sync", "q-sync", NewSyncCmd, upload, nil, manifest.ManifestFileNameGZ, 1},
		{"sync quiet", "q-sync-quiet", NewSyncCmd, upload, []string{"--quiet"}, manifest.ManifestFileNameGZ, 0},
		{"create upload", "q-create", NewCreatePipelineCmd, create, nil, manifest.ManifestFileNameGZ, 1},
		{"create upload quiet", "q-create-quiet", NewCreatePipelineCmd, create, []string{"--quiet"}, manifest.ManifestFileNameGZ, 0},
		{"migrate", "q-migrate", NewMigrateCmd, migrate, nil, manifest.ManifestFileNameGZ, 1},
		{"migrate quiet", "q-migrate-quiet", NewMigrateCmd, migrate, []string{"--quiet"}, manifest.ManifestFileNameGZ, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := append(append(tc.base(tc.prefix), "--region", testRegion), tc.args...)
			out, err := runOut(t, tc.cmd(), args...)
			require.NoError(t, err, out)
			id := uploadIDFromKeys(t, tc.prefix, e.keys(t, tc.prefix))
			require.Contains(t, e.keys(t, tc.prefix), tc.prefix+"/uploads/"+id+"/"+tc.manifest, "the upload must have written its manifest")
			assert.Equal(t, tc.wantLine, strings.Count(strings.ToLower(out), "manifest uploaded: s3://"), out)
		})
	}
}
