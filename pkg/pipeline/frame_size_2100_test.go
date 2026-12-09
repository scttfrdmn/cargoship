package pipeline

import (
	"bytes"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestApplyUploadSettings_FramesASizeBelowTheMinimumAtTheDefault pins #2100:
// --frame-size is 0 or at least MinFrameSize since #1627 (v0.52.0), but
// ApplyUploadSettings restored the frame size a state records with no check,
// so a state v0.51.1 or earlier saved with --frame-size 16 resumed at 16-byte
// frames. A recorded size in (0, MinFrameSize) now resumes at
// DefaultFrameSize, with one warning that names the upload and both sizes. 0
// (no frame index) and every size the flag takes are kept, with no warning.
func TestApplyUploadSettings_FramesASizeBelowTheMinimumAtTheDefault(t *testing.T) {
	const warning = "⚠️  Warning: upload u-2100's state records a frame size of %d bytes, below the 64 KiB minimum " +
		"(#1627), so this resume frames the chunks it stores at 16 MiB (16777216 bytes), the default; the chunks " +
		"already stored keep their frames\n"
	for _, tc := range []struct {
		name     string
		settings *resume.UploadSettings
		want     int64
		warns    bool
	}{
		{"a state with no settings", nil, DefaultFrameSize, false},
		{"no frame index", &resume.UploadSettings{FrameSize: 0}, 0, false},
		{"16 bytes", &resume.UploadSettings{FrameSize: 16}, DefaultFrameSize, true},
		{"a byte below the minimum", &resume.UploadSettings{FrameSize: MinFrameSize - 1}, DefaultFrameSize, true},
		{"the minimum", &resume.UploadSettings{FrameSize: MinFrameSize}, MinFrameSize, false},
		{"4 MiB", &resume.UploadSettings{FrameSize: 4 << 20}, 4 << 20, false},
		{"the default", &resume.UploadSettings{FrameSize: DefaultFrameSize}, DefaultFrameSize, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &PipelineConfig{UploadID: "u-2100", ResumeUploadID: "u-2100", FrameSize: 12345}
			var warn bytes.Buffer
			ApplyUploadSettings(cfg, tc.settings, &warn)
			assert.Equal(t, tc.want, cfg.FrameSize)
			if !tc.warns {
				assert.Empty(t, warn.String())
				return
			}
			assert.Equal(t, fmt.Sprintf(warning, tc.settings.FrameSize), warn.String())
		})
	}
}

// TestApplyUploadSettings_TakesANilWarn pins the #2100 review's first nit:
// ApplyUploadSettings is exported, and a nil warn panicked as it warned. A
// nil warn says nothing.
func TestApplyUploadSettings_TakesANilWarn(t *testing.T) {
	cfg := &PipelineConfig{ResumeUploadID: "u-2100"}
	assert.NotPanics(t, func() { ApplyUploadSettings(cfg, &resume.UploadSettings{FrameSize: 16}, nil) })
	assert.Equal(t, DefaultFrameSize, cfg.FrameSize)
}
