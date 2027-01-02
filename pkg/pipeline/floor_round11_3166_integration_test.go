//go:build integration

package pipeline

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/floor"
	"github.com/scttfrdmn/cargoship/internal/floor/floortest"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// gzipJSON3166 is raw as JSON, gzipped, as a manifest object stores it.
func gzipJSON3166(t *testing.T, raw map[string]any) []byte {
	t.Helper()
	data, err := json.Marshal(raw)
	require.NoError(t, err)
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	_, err = zw.Write(data)
	require.NoError(t, err)
	require.NoError(t, zw.Close())
	return buf.Bytes()
}

// TestRefuseNamedResume_ItsWarningNamesTheManifestTheFloorRefuses pins #3166
// review round 11's decision on refuseNamedResume: past a manifest under the
// prefix the format floor refuses, the resume of an interrupted upload stays
// a warning, as it removes nothing, and the warning names the object and the
// floor, and gives its way on once. The read of a partial manifest named no
// object.
func TestRefuseNamedResume_ItsWarningNamesTheManifestTheFloorRefuses(t *testing.T) {
	f := newModeFixture(t)
	below := func(id string) map[string]any {
		return map[string]any{"version": "2.3", "upload_id": id, "required_features": []any{}}
	}
	later := func(id string) map[string]any {
		return map[string]any{"version": "2.3", "upload_id": id,
			"required_features": []any{manifest.FormatFeatureFloor, "floor-v0.59"}}
	}
	for _, tc := range []struct {
		name, file, read string
		raw              func(id string) map[string]any
		is               error
		way              string
	}{
		{"a pre-floor partial", manifest.PartialManifestFileNameGZ, "read the partial manifest of upload", below,
			floor.ErrBelow, floor.PartialManifestWayOn},
		{"a later release's partial", manifest.PartialManifestFileNameGZ, "read the partial manifest of upload",
			later, floor.ErrNewer, floor.NewerWayOn},
		{"a pre-floor final", manifest.ManifestFileNameGZ, "read the manifest of upload", below, floor.ErrBelow,
			floor.ManifestWayOn},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prefix := fmt.Sprintf("named-resume-3166-%d", time.Now().UnixNano())
			resumed, other := "20261214-00000000000000aa", "20261214-00000000000000bb"
			key := manifest.UploadKey(prefix, other, tc.file)
			put2381(t, f, key, gzipJSON3166(t, tc.raw(other)))
			url := "s3://" + f.bucket + "/" + key

			_, err := readDatasetNames(f.ctx, f.plain, nil, f.bucket, prefix, resumed)
			require.ErrorIs(t, err, tc.is)
			assert.Contains(t, err.Error(), tc.read+" "+other)
			assert.Contains(t, err.Error(), url, "the read names the object")

			cfg := &PipelineConfig{S3Bucket: f.bucket, S3Prefix: prefix, ResumeUploadID: resumed}
			names := datasetNames(f.plain, nil, f.bucket, prefix, resumed)
			var rerr error
			stderr := captureStderr(t, func() { rerr = refuseNamedResume(context.Background(), cfg, names, true) })
			require.NoError(t, rerr, "a resume that removes nothing passes over it, with a warning")
			t.Log(stderr)
			assert.Contains(t, stderr, url, "it names the object")
			if tc.is == floor.ErrBelow {
				assert.Contains(t, stderr, "written by a release before "+floor.Release)
			} else {
				assert.Contains(t, stderr, "this archive needs a newer cargoship")
			}
			floortest.AssertEachWayOnOnce(t, stderr, tc.way)
			assert.NotRegexp(t, `(?i)\bfix\b`, stderr)
		})
	}
}
