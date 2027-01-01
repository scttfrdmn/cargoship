package pipeline

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/floor"
	"github.com/scttfrdmn/cargoship/internal/floor/floortest"
)

// TestRefuseNamedResume_AManifestTheFloorRefusesGetsNoAccessAdvice pins
// #3166 review round 10, item 7 and rule H: a resume refused as the
// manifests under its prefix couldn't all be read said "fix the access and
// retry" of one the format floor refused, a release before v0.58.0's or a
// later release's, whose access is not at fault. Its refusal gives its way
// on, once, and the resume's own step follows.
func TestRefuseNamedResume_AManifestTheFloorRefusesGetsNoAccessAdvice(t *testing.T) {
	cfg := &PipelineConfig{S3Bucket: "b", S3Prefix: "p", ResumeUploadID: "u"}
	for _, tc := range []struct {
		name string
		err  error
		way  string
	}{
		{"a release before v0.58.0's", floor.ManifestRefusal("manifest"), floor.ManifestWayOn},
		{"a later release's", floor.Later(errors.New("this archive needs a newer cargoship: its manifest requires " +
			`the format feature(s) "floor-v0.59", which this version doesn't understand`)), floor.NewerWayOn},
	} {
		t.Run(tc.name, func(t *testing.T) {
			listing := fmt.Errorf("read the manifest of upload B: %w", tc.err)
			names := func(context.Context) (map[string][]string, error) { return nil, listing }
			var err error
			stderr := captureStderr(t, func() { err = refuseNamedResume(context.Background(), cfg, names, false) })
			assert.Empty(t, stderr)
			require.Error(t, err)
			t.Log(err)
			assert.True(t, floor.Refused(err), "the refusal wraps the floor's: %v", err)
			assert.NotContains(t, err.Error(), "fix the access")
			assert.Contains(t, err.Error(), "Nothing was stored; start a new upload instead, without --resume and "+
				"--upload-id")
			floortest.AssertEachWayOnOnce(t, err.Error(), tc.way, "Nothing was stored")
		})
	}
	t.Run("another error still gets it", func(t *testing.T) {
		names := func(context.Context) (map[string][]string, error) {
			return nil, errors.New("read the manifest of upload B: AccessDenied")
		}
		var err error
		_ = captureStderr(t, func() { err = refuseNamedResume(context.Background(), cfg, names, false) })
		require.Error(t, err)
		assert.Contains(t, err.Error(), "Nothing was stored; fix the access and retry, or start a new upload instead")
	})
}
