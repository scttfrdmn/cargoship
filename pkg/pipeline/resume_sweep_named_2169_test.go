package pipeline

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// named2169 is a directory of a direct upload's files at the plain prefix p
// that holds a file of its source named like a manifest, as
// src/vendor/uploads/v1/manifest.txt is: an upload root below the upload's
// own (#2169).
const named2169 = "p/uploads/u/files/src/vendor/uploads/v1/"

// TestUnheld_AFileNamedLikeAManifestAtAPlainPrefix pins #2433 review, I1(a):
// the sweep of an upload's own root asks about each upload root below it,
// whatever the prefix. One that holds a file of the source named
// manifest.txt read as another upload's, so what a stopped run left there
// was neither deleted nor kept and booked: it was left, unbooked. It holds
// no manifest object now, so such an object is kept and booked (nested). One
// beside a manifest object is still another upload's.
func TestUnheld_AFileNamedLikeAManifestAtAPlainPrefix(t *testing.T) {
	left := named2169 + "lib.go"
	for _, tc := range []struct {
		name         string
		beside       string
		nested, held bool
	}{
		{name: "a file named manifest.txt", beside: "manifest.txt", nested: true},
		{name: "a manifest", beside: manifest.ManifestFileNameGZ, held: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stored := manifest.NewStoredUploads(rootLister{keys: []string{named2169 + tc.beside, left}}, "b")
			free, nested, unchecked, err := unheld(context.Background(), stored, []string{left},
				func(k string) string { return k }, []string{"p/uploads/u/"})
			require.NoError(t, err)
			assert.Empty(t, free, "in a root below the upload's own, never deleted as its own")
			assert.Empty(t, unchecked)
			if tc.nested {
				assert.Equal(t, []string{left}, nested, "kept and booked")
			}
			if tc.held {
				assert.Empty(t, nested, "left, as the upload's whose manifest is there")
			}
		})
	}
}

// TestSweepUploads_AbortsOneBesideAFileNamedLikeAManifest pins #2433
// review, I1(a) and N4: the sweep's one newly destructive step. A stopped
// run's quiet multipart upload in such a root, at the plain prefix p, read as
// another upload's and was left, billed. That root holds no manifest object,
// so the multipart upload is the upload's own, or one in a root nothing
// holds, and is aborted, as every such one is after the quiet period. One
// beside a manifest object is still left.
func TestSweepUploads_AbortsOneBesideAFileNamedLikeAManifest(t *testing.T) {
	now := time.Now()
	started := now.Add(-time.Minute)
	old := now.Add(-time.Hour)
	for _, tc := range []struct {
		name    string
		beside  string
		aborted []string
		swept   SweepTotal
	}{
		{name: "a file named manifest.txt", beside: "manifest.txt", aborted: []string{"quiet"},
			swept: SweepTotal{Uploads: 1, UploadBytes: 5}},
		{name: "a manifest", beside: manifest.ManifestFileNameGZ},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeSweep{
				objects: []types.Object{object(named2169+tc.beside, 10, old)},
				uploads: []types.MultipartUpload{mpu(named2169+"big.bin", "quiet", old)},
				parts:   map[string][]types.Part{"quiet": {part(5, old)}},
			}
			p := sweepPipeline(started)
			stderr := captureStderr(t, func() {
				p.sweepUploads(context.Background(), f, []string{"p/uploads/u/"}, started.Truncate(time.Second))
			})
			assert.Equal(t, tc.aborted, f.aborted, stderr)
			assert.Equal(t, tc.swept, p.swept)
			assert.NotContains(t, stderr, aws.ToString(f.uploads[0].Key), "nothing to say of either")
		})
	}
}

// rootLister answers ListObjectsV2 from keys, or with err.
type rootLister struct {
	keys []string
	err  error
}

func (l rootLister) ListObjectsV2(_ context.Context, in *s3.ListObjectsV2Input, _ ...func(*s3.Options)) (*s3.ListObjectsV2Output, error) {
	if l.err != nil {
		return nil, l.err
	}
	out := &s3.ListObjectsV2Output{}
	for _, k := range l.keys {
		if strings.HasPrefix(k, aws.ToString(in.Prefix)) {
			out.Contents = append(out.Contents, types.Object{Key: aws.String(k)})
		}
	}
	return out, nil
}
