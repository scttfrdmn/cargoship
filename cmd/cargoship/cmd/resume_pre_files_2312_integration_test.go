//go:build integration

package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestUploadResume_KeepsAndReportsTheCopiesADirectRunBefore1020Left is
// #2312 through the CLI: `upload --resume` of a direct upload a v0.43.x run
// stopped, with the local state that release saved, which records no
// settings (settleResume, modelessResumeMode). That release stored each file
// at uploads/<id>/<path> and saved no partial manifest, so the resume finds
// no saved progress and stores every file again. It keeps the stopped run's
// copies, says them on stderr, lists their keys in a file, and gives them in
// the --json result as legacy_kept. It deletes none of them (review round
// 2), and the upload restores.
func TestUploadResume_KeepsAndReportsTheCopiesADirectRunBefore1020Left(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	src := t.TempDir()
	files := map[string]string{"a.txt": "cargoship-test 2312 a\n", "docs/b.txt": "cargoship-test 2312 b\n",
		"c.txt": "cargoship-test 2312 c\n"}
	for rel, body := range files {
		p := filepath.Join(src, filepath.FromSlash(rel))
		require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o750))
		require.NoError(t, os.WriteFile(p, []byte(body), 0o600))
	}
	prefix := fmt.Sprintf("resume-pre-files-2312-cli-%d", time.Now().UnixNano())
	id := fmt.Sprintf("20261214-%016x", time.Now().UnixNano())
	t.Cleanup(func() { _ = resume.DeleteState(id) })

	// What the v0.43.x run stored before it stopped: two of the files, at the
	// keys that release gave them, with its metadata.
	var copies []string
	var copyBytes int64
	for _, rel := range []string{"a.txt", "docs/b.txt"} {
		abs := filepath.Join(src, filepath.FromSlash(rel))
		key := path.Join(prefix, "uploads", id, rel)
		_, err := e.s3.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(key),
			Body: strings.NewReader(files[rel]), Metadata: map[string]string{"cargoship-mode": "direct",
				"cargoship-file-path": abs, "cargoship-file-size": strconv.Itoa(len(files[rel]))}})
		require.NoError(t, err)
		copies = append(copies, key)
		copyBytes += int64(len(files[rel]))
	}
	slices.Sort(copies)
	// And the state it saved, with only that release's fields.
	stateDir, err := resume.GetStateDir()
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(stateDir, 0o700))
	started := time.Now().Add(-time.Hour).UTC()
	shards := []map[string]any{}
	for i := range 4 {
		shards = append(shards, map[string]any{"shard_id": i, "completed_files": 0, "completed_bytes": 0})
	}
	state, err := json.Marshal(map[string]any{
		"upload_id": id, "start_time": started, "last_save_time": started.Add(30 * time.Second),
		"source_dir": src, "bucket": e.bucket, "prefix": prefix, "region": testRegion,
		"storage_class": "STANDARD", "encrypt_manifest": false, "shard_count": 4, "shards": shards,
		"total_files": len(files), "total_bytes": 3 * len(files["a.txt"]),
		"completed_files": len(copies), "completed_bytes": copyBytes,
	})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(stateDir, id+resume.StateFileExtension), state, 0o600))

	var out, stdout string
	stderr := captureStderr(t, func() {
		stdout = captureStdout(t, func() { out, err = e.upload(t, src, prefix, "--resume", "--json") })
	})
	require.NoError(t, err, "%s\n%s\n%s", out, stdout, stderr)
	assert.Contains(t, out+stdout+stderr, "No saved progress for "+id)
	root := manifest.UploadKey(prefix, id, "")
	assert.Contains(t, stderr, fmt.Sprintf("⚠️  Kept 2 objects (%d B in STANDARD) under s3://%s/%s at keys a direct "+
		"upload before v0.44.0 stored its files at, which no manifest names (#2312).", copyBytes, e.bucket, root))

	var res struct {
		UploadID   string `json:"upload_id"`
		LegacyKept *struct {
			Objects int64 `json:"objects"`
			Bytes   int64 `json:"bytes"`
			ByClass map[string]struct {
				Objects int64 `json:"objects"`
				Bytes   int64 `json:"bytes"`
			} `json:"by_class"`
			KeysFile string `json:"keys_file"`
		} `json:"legacy_kept"`
	}
	start := strings.LastIndex(out, "{\n  \"upload_id\"")
	require.GreaterOrEqual(t, start, 0, "the JSON result is printed:\n%s", out)
	require.NoError(t, json.Unmarshal([]byte(out[start:]), &res), out)
	assert.Equal(t, id, res.UploadID, "the resume kept the upload's ID")
	require.NotNil(t, res.LegacyKept, "the result gives what it kept:\n%s", out[start:])
	assert.Equal(t, int64(2), res.LegacyKept.Objects)
	assert.Equal(t, copyBytes, res.LegacyKept.Bytes)
	assert.Equal(t, int64(2), res.LegacyKept.ByClass["STANDARD"].Objects)
	assert.Equal(t, copyBytes, res.LegacyKept.ByClass["STANDARD"].Bytes)
	require.NotEmpty(t, res.LegacyKept.KeysFile)
	listed, err := os.ReadFile(res.LegacyKept.KeysFile)
	require.NoError(t, err)
	assert.Equal(t, strings.Join(copies, "\n")+"\n", string(listed))

	for _, k := range copies {
		_, err := e.s3.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(k)})
		assert.NoError(t, err, "%s is kept", k)
	}
	m, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, id)
	require.NoError(t, err)
	assert.Len(t, m.Files, len(files), "the resume stored every file")
	for _, fe := range m.Files {
		assert.False(t, slices.Contains(copies, fe.S3Key), "%s isn't read from a copy", fe.Path)
	}
	assert.Equal(t, files, restoredTree(t, e, prefix, id), "the upload restores the source")
}
