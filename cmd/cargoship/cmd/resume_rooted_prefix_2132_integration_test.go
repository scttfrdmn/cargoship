//go:build integration

package cmd

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// stateV0431 is a local resume state as v0.43.1 saved it
// (v0.43.1:pkg/resume/types.go, UploadState): it records no settings, and
// its prefix is the destination's as typed, past the bucket's slash, with a
// trailing slash trimmed (v0.43.1:cmd/cargoship/cmd/upload.go,
// parseS3Destination), so `s3://b//x` is "/x".
type stateV0431 struct {
	UploadID        string            `json:"upload_id"`
	StartTime       time.Time         `json:"start_time"`
	LastSave        time.Time         `json:"last_save_time"`
	SourceDir       string            `json:"source_dir"`
	Bucket          string            `json:"bucket"`
	Prefix          string            `json:"prefix"`
	Region          string            `json:"region,omitempty"`
	StorageClass    string            `json:"storage_class,omitempty"`
	KMSKeyID        string            `json:"kms_key_id,omitempty"`
	EncryptManifest bool              `json:"encrypt_manifest"`
	ChunkSizeMB     int               `json:"chunk_size_mb,omitempty"`
	ShardCount      int               `json:"shard_count,omitempty"`
	TotalFiles      int64             `json:"total_files"`
	TotalBytes      int64             `json:"total_bytes"`
	CompletedFiles  int64             `json:"completed_files"`
	CompletedBytes  int64             `json:"completed_bytes"`
	Shards          []shardStateV0431 `json:"shards,omitempty"`
	FileHashes      map[string]string `json:"file_hashes,omitempty"`
}

// shardStateV0431 is v0.43.1's ShardState.
type shardStateV0431 struct {
	ShardID         int   `json:"shard_id"`
	CompletedFiles  int64 `json:"completed_files"`
	CompletedBytes  int64 `json:"completed_bytes"`
	CompletedChunks int   `json:"completed_chunks,omitempty"`
}

// saveStateV0431 saves st where v0.43.1 saved it, as it saved it: indented
// JSON, mode 0644, at ~/.cargoship/state/<id>.json (v0.43.1:pkg/resume/state.go,
// SaveState). It returns the file's path.
func saveStateV0431(t *testing.T, st stateV0431) string {
	t.Helper()
	dir, err := resume.GetStateDir()
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(dir, 0o755))
	data, err := json.MarshalIndent(st, "", "  ")
	require.NoError(t, err)
	path := filepath.Join(dir, st.UploadID+resume.StateFileExtension)
	require.NoError(t, os.WriteFile(path, data, 0o644))
	t.Cleanup(func() { _ = resume.DeleteState(st.UploadID) })
	return path
}

// TestResume_AStateARootedPrefixRecordsIsRefused pins #2132 (a). A release
// before v0.44.0 (#1012) kept the slash after the bucket in `s3://b//x`, so
// an upload stopped there saved its state with the prefix "/x", and stored
// its objects under /x/uploads/<id>/. `cargoship resume <id>` set the
// pipeline's prefix to "/x" as saved: it found no saved progress, stored the
// chunks under /x/uploads/<id>/, the manifest under the normalized
// x/uploads/<id>/, and reported the upload complete, though `restore`
// couldn't read it back. The resume is refused now, exit 1, before any
// write, naming the upload and where it is stored.
func TestResume_AStateARootedPrefixRecordsIsRefused(t *testing.T) {
	e := newUploadEmulator(t)
	src := interruptedSource(t)
	abs, err := filepath.Abs(src)
	require.NoError(t, err)
	const id = "20261209-rooted2132"
	started := time.Now().Add(-time.Hour)
	path := saveStateV0431(t, stateV0431{
		UploadID: id, StartTime: started, LastSave: started.Add(time.Minute),
		SourceDir: abs, Bucket: e.bucket, Prefix: "/x", Region: testRegion, StorageClass: "STANDARD",
		ShardCount: 2, TotalFiles: interruptedFiles, TotalBytes: interruptedFiles * 4 << 10,
		CompletedFiles: 400, CompletedBytes: 400 * 4 << 10,
		Shards: []shardStateV0431{{ShardID: 0, CompletedFiles: 400, CompletedBytes: 400 * 4 << 10, CompletedChunks: 1},
			{ShardID: 1}},
	})
	saved, err := os.ReadFile(path)
	require.NoError(t, err)

	out, err := runResumeCmd(t, id)
	stored := append(e.keys(t, "/x"), e.keys(t, "x")...)
	if err == nil {
		t.Logf("the resume stored %d object(s), such as %v", len(stored), stored[:min(len(stored), 4)])
	}
	require.Error(t, err, "a resume of a state saved with the prefix /x:\n%s", out)
	t.Log(err)
	assert.Equal(t, ExitError, ExitCode(err))
	assert.ErrorContains(t, err, "upload "+id+" was started by a release before v0.44.0 at s3://"+e.bucket+"//x")
	assert.ErrorContains(t, err, "/x/uploads/"+id+"/")
	assert.ErrorContains(t, err, "Nothing was written")
	assert.ErrorContains(t, err, fmt.Sprintf("`cargoship upload %s s3://%s/x`", shellWord(abs), e.bucket))
	assert.ErrorContains(t, err, "`cargoship resume clean "+id+"`")
	assert.NotContains(t, out, "resumed and completed")
	assert.Empty(t, stored, "nothing is stored, under /x/ or x/")
	now, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, string(saved), string(now), "the state isn't saved again")
}
