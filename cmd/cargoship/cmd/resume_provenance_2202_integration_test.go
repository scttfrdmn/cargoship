//go:build integration

package cmd

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
)

// TestResumes_KeepTheUploadsProvenance pins #2202 on every resume path. An
// upload run with --git-metadata or --dvc-stage records the commit and the DVC
// stage its files came from, but the pipeline embeds them only as it
// finalizes the manifest, and the resume state recorded neither. So
// `cargoship resume` and `create upload --resume` wrote a manifest with
// neither, and so did `upload --resume` unless the flags were given again,
// and each exited 0. Each now writes the provenance the upload was started
// with.
func TestResumes_KeepTheUploadsProvenance(t *testing.T) {
	git := &manifest.GitMetadata{Commit: strings.Repeat("ab", 20), Branch: "main", Tag: "v0.1.0",
		Remote: "https://example.invalid/data.git", Dirty: true}
	dvc := &manifest.DVCPipeline{StageName: "train", PipelineFile: "dvc.yaml", Command: "python train.py",
		Deps:       []manifest.DVCDep{{Path: "data/raw", MD5: "0123456789abcdef0123456789abcdef", Size: 7}},
		Outputs:    []manifest.DVCOut{{Path: "model.pkl", MD5: "fedcba9876543210fedcba9876543210", Size: 9}},
		Params:     map[string]any{"lr": 0.01, "model": "resnet"}, // as JSON reads them back
		ExecutedAt: time.Date(2026, 12, 1, 2, 3, 4, 0, time.UTC), LockHash: "00112233445566778899aabbccddeeff"}
	for _, tc := range []struct {
		name   string
		resume func(t *testing.T, e *uploadEmulator, src, prefix, id string) (string, error)
	}{
		{"cargoship resume", func(t *testing.T, _ *uploadEmulator, _, _, id string) (string, error) {
			return runResumeCmd(t, id)
		}},
		{"upload --resume", func(t *testing.T, e *uploadEmulator, src, prefix, _ string) (string, error) {
			return e.upload(t, src, prefix, "--resume")
		}},
		{"create upload --resume", func(t *testing.T, e *uploadEmulator, src, prefix, id string) (string, error) {
			return runCreateUploadDirs(t, e, src, "--prefix", prefix, "--resume", "--upload-id", id)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			src := interruptedSource(t)
			prefix := fmt.Sprintf("resume-2202-%d", time.Now().UnixNano())
			id := fmt.Sprintf("20261213-%016x", time.Now().UnixNano())
			e.interruptedUploadWith(t, src, prefix, id, func(cfg *pipeline.PipelineConfig) {
				cfg.GitMetadataData, cfg.DVCPipelineData = git, dvc
			})

			out, err := tc.resume(t, e, src, prefix, id)
			require.NoError(t, err, out)
			m, err := manifest.DownloadFromS3(context.Background(), e.s3, e.bucket, prefix, id)
			require.NoError(t, err, out)
			require.Len(t, m.Files, interruptedFiles, "the resume completes the upload")
			assert.Equal(t, git, m.GitMetadata, "the resumed upload's manifest records the commit it was started from")
			assert.Equal(t, dvc, m.DVCPipeline, "and its DVC stage")
		})
	}
}
