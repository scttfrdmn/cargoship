package pipeline

import (
	"io"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestUploadSettings_TrackDeletes: a resumed sync's manifest records
// whether the sync tracks deletes as the interrupted one would have (#1757),
// and an upload, or a state saved before v0.52.0, records nothing.
func TestUploadSettings_TrackDeletes(t *testing.T) {
	for _, track := range []bool{false, true} {
		orig := &PipelineConfig{UploadID: "u", SyncType: "incremental", TrackDeletes: &track}
		st := NewUploadState(orig)
		require.NotNil(t, st.Settings.TrackDeletes)
		got := &PipelineConfig{}
		ApplyUploadSettings(got, st.Settings, io.Discard)
		require.NotNil(t, got.TrackDeletes, "track_deletes %v survives a resume", track)
		assert.Equal(t, track, *got.TrackDeletes)
		*got.TrackDeletes = !track
		assert.Equal(t, track, *st.Settings.TrackDeletes, "a copy, not an alias")
	}
	st := NewUploadState(&PipelineConfig{UploadID: "u"})
	assert.Nil(t, st.Settings.TrackDeletes, "an upload isn't a sync")
	got := &PipelineConfig{}
	ApplyUploadSettings(got, st.Settings, io.Discard)
	assert.Nil(t, got.TrackDeletes)
}
