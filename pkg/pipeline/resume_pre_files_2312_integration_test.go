//go:build integration

package pipeline

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/floor"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestResume_RefusesAStateADirectRunBefore1020Saved pins the format floor
// (#3166) on #2312's resume. A direct upload from v0.31.0 to v0.43.x stored
// each file at uploads/<id>/<path>, before #1020 moved them under files/,
// and left of a run stopped part way those objects and a local resume state
// with no settings. #2312's resume kept and reported those copies, and
// refused to store over one. The state carries no format floor, so the
// resume is refused now, with the one message, before it stores anything,
// whether it would store the files or pack them into chunks: the pipeline
// isn't made, as `cargoship resume` refuses the state before it makes one,
// and the copies and the state are left as they were, the state for `resume
// clean` to remove. The copies' sweep and refusal go with #3168.
func TestResume_RefusesAStateADirectRunBefore1020Saved(t *testing.T) {
	for _, mode := range []string{resume.TransferModeDirect, resume.TransferModeChunked} {
		t.Run(mode, func(t *testing.T) {
			f := newModeFixture(t)
			src := t.TempDir()
			writeSource2312(t, src, "a.txt", "files/x.txt", "shard-0/chunk-0.tar.zst")
			prefix := fmt.Sprintf("resume-pre-files-2312-%s-%d", mode, time.Now().UnixNano())
			uploadID := fmt.Sprintf("u-%d", time.Now().UnixNano())
			root := manifest.UploadKey(prefix, uploadID, "")
			copies := []string{root + "a.txt", root + "files/x.txt", root + "shard-0/chunk-0.tar.zst"}
			for _, k := range copies {
				rel := strings.TrimPrefix(k, root)
				putCopyBefore1020(t, f, k, filepath.Join(src, filepath.FromSlash(rel)), rel+", as it was",
					types.StorageClassStandard)
			}
			_, err := NewPipeline(resumeBefore1020(t, f, mode, prefix, uploadID, src, len(copies)))
			require.Error(t, err, "the pipeline resumes a state such a release saved")
			assert.ErrorIs(t, err, floor.ErrBelow)
			assert.Contains(t, err.Error(), "the resume state of upload "+uploadID+": "+floor.Message)
			assert.ElementsMatch(t, copies, f.allKeys(t, root), "the resume stored nothing, and deleted nothing")
			for _, k := range copies {
				out, err := f.plain.GetObject(f.ctx, &s3.GetObjectInput{Bucket: aws.String(f.bucket), Key: aws.String(k)})
				require.NoError(t, err, "%s is kept", k)
				body, err := io.ReadAll(out.Body)
				_ = out.Body.Close()
				require.NoError(t, err)
				assert.Equal(t, strings.TrimPrefix(k, root)+", as it was", string(body), "%s is as it was", k)
			}
			assert.True(t, resume.StateExists(uploadID), "the state is left, for resume clean")
		})
	}
}

// putCopyBefore1020 stores body at key, as a direct upload from v0.31.0 to
// v0.43.x stored its copy of the file at abs: in class, with the metadata
// that release's uploader gave it (v0.43.1 pkg/pipeline/direct_uploader.go).
func putCopyBefore1020(t *testing.T, f *modeFixture, key, abs, body string, class types.StorageClass) {
	t.Helper()
	_, err := f.plain.PutObject(f.ctx, &s3.PutObjectInput{Bucket: aws.String(f.bucket), Key: aws.String(key),
		Body: strings.NewReader(body), ContentType: aws.String("application/octet-stream"), StorageClass: class,
		Metadata: map[string]string{"cargoship-mode": "direct", "cargoship-file-path": abs,
			"cargoship-file-size": strconv.Itoa(len(body))}})
	require.NoError(t, err)
}

// resumeBefore1020 writes the resume state a direct upload from v0.31.0 to
// v0.43.x saved of uploadID, of src to prefix, stopped after it stored
// stored files (pkg/resume.UploadState at v0.43.1), and returns the config
// of the pipeline that resumes it in mode.
func resumeBefore1020(t *testing.T, f *modeFixture, mode, prefix, uploadID, src string, stored int) *PipelineConfig {
	t.Helper()
	t.Cleanup(func() { _ = resume.RemoveStateAsAsked(uploadID, io.Discard) })
	stateDir, err := resume.GetStateDir()
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(stateDir, 0o700))
	started := time.Now().Add(-time.Minute).UTC()
	const shards = 4
	shardStates := make([]map[string]any, shards)
	for i := range shardStates {
		shardStates[i] = map[string]any{"shard_id": i, "completed_files": 0, "completed_bytes": 0}
	}
	state, err := json.Marshal(map[string]any{
		"upload_id": uploadID, "start_time": started, "last_save_time": started.Add(30 * time.Second),
		"source_dir": src, "bucket": f.bucket, "prefix": prefix, "region": f.region,
		"storage_class": string(types.StorageClassStandard), "encrypt_manifest": false, "shard_count": shards,
		"shards": shardStates, "total_files": stored + 1, "total_bytes": 1024, "completed_files": stored,
		"completed_bytes": 512,
	})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(stateDir, uploadID+resume.StateFileExtension), state, 0o600))
	base := PipelineConfig{
		ScannerWorkers: 1, ArchiverWorkers: 1, UploaderWorkers: 1,
		S3Bucket: f.bucket, S3Prefix: prefix, S3Region: f.region, S3StorageClass: string(types.StorageClassStandard),
		UseRealS3: true, S3PartSize: 5 * 1024 * 1024, UploadID: uploadID,
		EnableManifest: true, EnablePartialManifest: true, CleanupOnFailure: true, EnableLocalState: true,
		PartialManifestSaveInterval: time.Hour, LocalStateSaveInterval: time.Hour,
		SourcePath: src, DirectUploadWorkers: 2,
		EnableMultiPrefix: true, ShardCount: shards, WorkersPerPrefix: 1,
	}
	// As `cargoship resume` builds it, but the state's settings, which it
	// reads from the state, which is refused.
	cfg := &base
	cfg.ResumeMode, cfg.ResumeUploadID = true, uploadID
	if mode == resume.TransferModeDirect {
		cfg.ForceDirectUpload = true
	} else {
		RequireChunkedUpload(cfg)
	}
	cfg.S3Client = f.client(http.DefaultTransport)
	return cfg
}

// writeSource2312 writes each of files under src, its path its content.
func writeSource2312(t *testing.T, src string, files ...string) {
	t.Helper()
	for _, rel := range files {
		abs := filepath.Join(src, filepath.FromSlash(rel))
		require.NoError(t, os.MkdirAll(filepath.Dir(abs), 0o700))
		require.NoError(t, os.WriteFile(abs, []byte(rel+", now"), 0o600))
	}
}
