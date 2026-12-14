//go:build integration

package cmd

import (
	"bytes"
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
)

// TestResumes_ReuploadAChunkThatIsGone pins #2201 on every resume path. A
// resume skipped each chunk its partial manifest records without checking
// that S3 still holds it: only `create upload --resume --skip-existing` asked
// S3. A `delete` that removes data and then stops keeps the partial manifest
// and the local state, so the resume after it "completed" with a manifest
// naming chunks that were gone. Each resume, with its defaults, now HEADs the
// chunks it would skip, sends again the files of one that is gone, and leaves
// an upload whose every object is there and which restores.
func TestResumes_ReuploadAChunkThatIsGone(t *testing.T) {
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
			ctx := context.Background()
			src := interruptedSource(t)
			prefix := fmt.Sprintf("resume-2201-%d", time.Now().UnixNano())
			id := fmt.Sprintf("20261213-%016x", time.Now().UnixNano())
			e.interruptedPipelineUpload(t, src, prefix, id, "")

			pm, err := manifest.DownloadPartialManifestFromS3(ctx, e.s3, e.bucket, prefix, id)
			require.NoError(t, err, "the interrupted run saves its partial manifest")
			var gone []string
			for _, c := range pm.Chunks {
				if c.S3Key != "" && !c.UploadedAt.IsZero() {
					gone = append(gone, prefix+"/"+c.S3Key)
				}
			}
			require.NotEmpty(t, gone, "the interrupted run recorded a stored chunk")
			for _, key := range gone {
				_, err := e.s3.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(key)})
				require.NoError(t, err)
			}

			out, err := tc.resume(t, e, src, prefix, id)
			require.NoError(t, err, out)

			m, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, id)
			require.NoError(t, err, out)
			require.Len(t, m.Files, interruptedFiles)
			named := map[string]bool{}
			for _, c := range m.Chunks {
				named[prefix+"/"+c.S3Key] = true
			}
			for _, f := range m.Files {
				named[prefix+"/"+f.S3Key] = true
			}
			for key := range named {
				_, err := e.s3.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(key)})
				assert.NoError(t, err, "the final manifest names %s, which must be stored", key)
			}
			for _, key := range gone {
				assert.False(t, named[key], "the final manifest must not name the deleted chunk %s", key)
			}

			dest := t.TempDir()
			url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + id
			rout, err := runOut(t, NewRestoreCmd(), url, dest, "--region", testRegion, "--all")
			require.NoError(t, err, rout)
			entries, err := os.ReadDir(src)
			require.NoError(t, err)
			require.Len(t, entries, interruptedFiles)
			for _, ent := range entries {
				want, err := os.ReadFile(filepath.Join(src, ent.Name()))
				require.NoError(t, err)
				got, err := os.ReadFile(filepath.Join(dest, ent.Name()))
				require.NoError(t, err, "restore %s", ent.Name())
				require.True(t, bytes.Equal(want, got), "restored %s differs", ent.Name())
			}
		})
	}
}
