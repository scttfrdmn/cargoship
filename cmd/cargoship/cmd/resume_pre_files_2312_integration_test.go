//go:build integration

package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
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

	"github.com/scttfrdmn/cargoship/internal/floor"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestUploadResume_RefusesAStateADirectRunBefore1020Saved is #2312 through
// the CLI, since the format floor (#3166): `upload --resume` of a direct
// upload a v0.43.x run stopped, with the local state that release saved.
// That release stored each file at uploads/<id>/<path> and saved no partial
// manifest; before the floor the resume stored every file again and kept
// and reported the stopped run's copies. The state carries no format floor,
// so the resume is refused, exit 1, naming the state and the floor's one
// message, before anything is uploaded: the copies are left, no manifest is
// written, and the state is left as it was for that release to resume.
func TestUploadResume_RefusesAStateADirectRunBefore1020Saved(t *testing.T) {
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
	t.Cleanup(func() { _ = resume.RemoveStateAsAsked(id, io.Discard) })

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
	statePath := filepath.Join(stateDir, id+resume.StateFileExtension)
	require.NoError(t, os.WriteFile(statePath, state, 0o600))

	var out, stdout string
	stderr := captureStderr(t, func() {
		stdout = captureStdout(t, func() { out, err = e.upload(t, src, prefix, "--resume", "--json") })
	})
	require.Error(t, err, "%s\n%s\n%s", out, stdout, stderr)
	assert.Equal(t, ExitError, ExitCode(err), "%v", err)
	all := out + stdout + stderr
	assert.Contains(t, all, "the resume state of upload "+id+": "+floor.Message)
	assert.Contains(t, all, statePath, "the refusal names the state")
	assert.Contains(t, err.Error(), "Nothing was uploaded")

	for _, k := range copies {
		_, err := e.s3.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(k)})
		assert.NoError(t, err, "%s is left", k)
	}
	assert.Equal(t, copies, e.keys(t, prefix), "nothing was uploaded")
	_, err = manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, id)
	assert.Error(t, err, "no manifest is written")
	saved, err := os.ReadFile(statePath)
	require.NoError(t, err, "the state is left")
	assert.Equal(t, string(state), string(saved), "the state is left as that release saved it")
}
