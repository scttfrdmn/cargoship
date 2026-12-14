//go:build integration

package cmd

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestResume_RefusesWhenMostStoredFilesAreGone pins #2204. The #1959 guard
// refused a resume whose source held none of the files its upload stored,
// and nothing short of that: with one stored file still there, the resume
// left every other one out of its manifest, deleted the chunk that held
// them, and exited 0. That is what a source with a sub-mount gone looks
// like, and a fresh run of the same command would have deleted nothing. A
// resume now refuses when more of the stored files are gone than the cap
// allows, sync's default 50% for an upload, and stores and deletes nothing.
// Under the cap it resumes, and leaves out the files that are gone, as
// before.
func TestResume_RefusesWhenMostStoredFilesAreGone(t *testing.T) {
	for _, tc := range []struct {
		name    string
		keep    func(n int) int // of the n stored files, how many to leave in the source
		refused bool
	}{
		{"all but one gone", func(int) int { return 1 }, true},
		{"over half gone", func(n int) int { return n/2 - 1 }, true},
		{"half gone", func(n int) int { return n - n/2 }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			ctx := context.Background()
			src := interruptedSource(t)
			prefix := fmt.Sprintf("resume-2204-%d", time.Now().UnixNano())
			id := fmt.Sprintf("20261213-%016x", time.Now().UnixNano())
			e.interruptedPipelineUpload(t, src, prefix, id, "")

			pm, err := manifest.DownloadPartialManifestFromS3(ctx, e.s3, e.bucket, prefix, id)
			require.NoError(t, err)
			var stored []string
			var chunks []string
			for _, c := range pm.Chunks {
				if c.S3Key != "" && !c.UploadedAt.IsZero() {
					chunks = append(chunks, prefix+"/"+c.S3Key)
				}
			}
			for _, f := range pm.Files {
				if f.S3Key != "" {
					stored = append(stored, f.Path)
				}
			}
			require.NotEmpty(t, chunks)
			require.Greater(t, len(stored), 4, "the interrupted run stored a chunk of files")
			kept := tc.keep(len(stored))
			for _, path := range stored[kept:] {
				require.NoError(t, os.Remove(filepath.FromSlash(path)))
			}

			out, err := runResumeCmd(t, id)
			if !tc.refused {
				require.NoError(t, err, out)
				m, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, id)
				require.NoError(t, err)
				assert.Len(t, m.Files, interruptedFiles-(len(stored)-kept), "the files that are gone are left out")
				return
			}
			require.Error(t, err, out)
			gone := len(stored) - kept
			assert.Contains(t, err.Error(), fmt.Sprintf("refusing to resume upload %s: %d of the %d files it stored "+
				"from %s are not there now, over the default 50%% cap: ", id, gone, len(stored), filepath.ToSlash(src)))
			assert.Contains(t, err.Error(), fmt.Sprintf(" and %d more. ", gone-5), "the first five are named")
			assert.Contains(t, err.Error(), "nothing was stored or deleted, and the resume state is kept")
			assert.Contains(t, err.Error(), "`cargoship resume clean "+id+"`")
			for _, key := range chunks {
				_, herr := e.s3.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(key)})
				assert.NoError(t, herr, "the chunk %s that holds the stored files is kept", key)
			}
			assert.True(t, resume.StateExists(id), "the resume state is kept")
			_, err = manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, id)
			assert.Error(t, err, "no final manifest is stored")
		})
	}
}
