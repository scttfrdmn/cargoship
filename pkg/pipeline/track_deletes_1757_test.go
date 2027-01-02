package pipeline

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestUploadSettings_TrackDeletes: a resumed sync's manifest records
// whether the sync tracks deletes as the interrupted one would have (#1757).
// #3170: an upload records false, and a resume of it too: it records no
// deletion.
func TestUploadSettings_TrackDeletes(t *testing.T) {
	for _, tc := range []struct {
		name string
		cfg  *PipelineConfig
		want bool
	}{
		{"a sync that tracks deletes", &PipelineConfig{UploadID: "u", SyncType: "incremental", TrackDeletes: true}, true},
		{"a sync that doesn't", &PipelineConfig{UploadID: "u", SyncType: "incremental"}, false},
		{"an upload", &PipelineConfig{UploadID: "u"}, false},
	} {
		st := NewUploadState(tc.cfg)
		require.NotNil(t, st.Settings, tc.name)
		assert.Equal(t, tc.want, st.Settings.TrackDeletes, tc.name)
		got := &PipelineConfig{TrackDeletes: !tc.want}
		ApplyUploadSettings(got, st.Settings)
		assert.Equal(t, tc.want, got.TrackDeletes, "%s: it survives a resume", tc.name)
	}
}
