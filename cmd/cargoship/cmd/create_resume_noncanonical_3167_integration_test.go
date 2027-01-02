//go:build integration

package cmd

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestCreateUploadResume_ANonCanonicalPrefixIsRefused pins #3167 for
// `create upload --resume`, which normalizes --prefix, so a run with
// --prefix x matches an upload whose local state and partial manifest record
// "/x" or "x//", a spelling no release since v0.58.0 starts an upload under.
// A resume keys the upload's objects under the prefix as recorded, where no
// reader looks, so each route to it, by --upload-id or by the partial
// manifest, with the local state or without it, is refused, exit 1, before
// any write, and the local state is kept as it was.
func TestCreateUploadResume_ANonCanonicalPrefixIsRefused(t *testing.T) {
	for _, tc := range []struct {
		name, prefix string
		keepState    bool // the local state is there, not removed (`resume clean`)
		byID         bool // --upload-id names the upload
	}{
		{name: "a leading slash, --upload-id", prefix: "/x", keepState: true, byID: true},
		{name: "a leading slash, --upload-id, the local state removed", prefix: "/x", byID: true},
		{name: "a leading slash, found by its partial manifest", prefix: "/x", keepState: true},
		{name: "a leading slash, found by its partial manifest, the local state removed", prefix: "/x"},
		{name: "two trailing slashes, --upload-id", prefix: "x//", keepState: true, byID: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			src, err := filepath.Abs(interruptedSource(t))
			require.NoError(t, err)
			id := fmt.Sprintf("20270101-%016x", time.Now().UnixNano())
			e.interruptedUploadWith(t, src, tc.prefix, id, func(*pipeline.PipelineConfig) {})
			m, err := manifest.DownloadPartialManifestFromS3(context.Background(), e.s3, e.bucket, "x", id)
			require.NoError(t, err, "the partial manifest is under x/uploads/%s/", id)
			require.Equal(t, tc.prefix, m.Prefix, "it records the prefix as given")
			dir, err := resume.GetStateDir()
			require.NoError(t, err)
			state := filepath.Join(dir, id+resume.StateFileExtension)
			saved, err := os.ReadFile(state)
			require.NoError(t, err)
			if !tc.keepState {
				require.NoError(t, resume.DeleteStateNoting(id, resume.NotesTo(io.Discard)))
			}
			before := e.bucketObjects3167(t)

			args := []string{src, "--prefix", "x", "--resume"}
			if tc.byID {
				args = append(args, "--upload-id", id)
			}
			out, err := runCreateUploadDirs(t, e, args...)
			require.Error(t, err, "a resume of upload %s, saved with the prefix %q:\n%s", id, tc.prefix, out)
			t.Log(err)
			assert.Equal(t, ExitError, ExitCode(err))
			assert.ErrorContains(t, err, "refusing to resume upload "+id+": ")
			assert.ErrorContains(t, err, fmt.Sprintf("records the prefix %q, which isn't canonical: its canonical "+
				"spelling is \"x\"", tc.prefix))
			assert.ErrorContains(t, err, "Nothing was written")
			assert.NotContains(t, out, "Resuming upload")
			assert.Equal(t, before, e.bucketObjects3167(t), "nothing is stored, replaced or removed")
			now, err := os.ReadFile(state)
			if tc.keepState {
				require.NoError(t, err)
				assert.Equal(t, string(saved), string(now), "the state isn't saved again")
			} else {
				assert.ErrorIs(t, err, os.ErrNotExist, "no state is saved")
			}
		})
	}
}

// bucketObjects3167 returns the ETag of every object in the emulator's
// bucket, by key.
func (e *uploadEmulator) bucketObjects3167(t *testing.T) map[string]string {
	t.Helper()
	objects := map[string]string{}
	p := s3.NewListObjectsV2Paginator(e.s3, &s3.ListObjectsV2Input{Bucket: aws.String(e.bucket)})
	for p.HasMorePages() {
		page, err := p.NextPage(context.Background())
		require.NoError(t, err)
		for _, o := range page.Contents {
			objects[aws.ToString(o.Key)] = aws.ToString(o.ETag)
		}
	}
	return objects
}
