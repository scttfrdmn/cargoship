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

	"github.com/scttfrdmn/cargoship/internal/floor"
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
// any write, and the local state is kept as it was. #3168: a partial
// manifest that records such a prefix is refused as it is read, as the
// format floor refuses, so a route that reads it before the local state is
// refused so.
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
			e.interruptedUploadWith(t, src, "x", id, func(*pipeline.PipelineConfig) {})
			e.recordPrefix3168(t, id, tc.prefix)
			_, err = manifest.DownloadPartialManifestFromS3(context.Background(), e.s3, e.bucket, "x", id)
			require.Error(t, err, "the partial manifest under x/uploads/%s/ records %q", id, tc.prefix)
			assert.True(t, floor.Refused(err), "%v", err)
			dir, err := resume.GetStateDir()
			require.NoError(t, err)
			state := filepath.Join(dir, id+resume.StateFileExtension)
			saved, err := os.ReadFile(state)
			require.NoError(t, err)
			if !tc.keepState {
				require.NoError(t, resume.DeleteState(id))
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
			if tc.keepState && tc.byID {
				assert.ErrorContains(t, err, "refusing to resume upload "+id+": ")
				assert.ErrorContains(t, err, fmt.Sprintf("records the prefix %q, which isn't canonical: its canonical "+
					"spelling is \"x\"", tc.prefix))
				assert.ErrorContains(t, err, "Nothing was written")
			} else {
				// #3168: with no local state to judge, the partial manifest is
				// read first, and it records a prefix that isn't canonical, so
				// it is refused as the floor refuses.
				assert.ErrorContains(t, err, fmt.Sprintf("manifest: prefix %q is not its canonical spelling \"x\"",
					tc.prefix))
				assert.True(t, floor.Refused(err), "%v", err)
			}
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

// recordPrefix3168 makes the interrupted upload id, stored under x, one a
// release before v0.58.0 stored under prefix, a spelling of x that isn't
// canonical, as the pipeline refuses to store one since #3168: its partial
// manifest and its local state record prefix.
func (e *uploadEmulator) recordPrefix3168(t *testing.T, id, prefix string) {
	t.Helper()
	ctx := context.Background()
	m, err := manifest.DownloadPartialManifestFromS3(ctx, e.s3, e.bucket, "x", id)
	require.NoError(t, err)
	m.Prefix = prefix
	body, err := m.ToJSONCompressed()
	require.NoError(t, err)
	_, err = e.s3.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(e.bucket),
		Key: aws.String(manifest.UploadKey("x", id, manifest.PartialManifestFileNameGZ)), Body: bytes.NewReader(body)})
	require.NoError(t, err)
	st, err := resume.LoadState(id)
	require.NoError(t, err)
	st.Prefix = prefix
	require.NoError(t, resume.SaveState(st))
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
