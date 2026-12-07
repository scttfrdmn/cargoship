package cmd

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestUploadManifestState_Refusal: an interrupted upload is refused while its
// partial manifest, or anything else under it, was written within
// interruptedQuietPeriod. A running upload whose partial manifest saves keep
// failing shows only by the chunks it stores (#1621).
func TestUploadManifestState_Refusal(t *testing.T) {
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	old := now.Add(-time.Hour)
	for _, tc := range []struct {
		name string
		st   uploadManifestState
		want string // a substring of the refusal; "" for none
	}{
		{"stopped", uploadManifestState{saved: old, written: old, now: now}, ""},
		{"nothing else stored", uploadManifestState{saved: old, now: now}, ""},
		{"completed meanwhile", uploadManifestState{final: true, saved: old, now: now}, "final manifest is stored now"},
		{"partial manifest saved recently", uploadManifestState{saved: now.Add(-time.Minute), written: old, now: now},
			"partial manifest was saved 1m0s ago"},
		{"a chunk stored recently", uploadManifestState{saved: old, written: now.Add(-2 * time.Minute), now: now},
			"an object under it was written 2m0s ago"},
		{"a chunk stored just past the quiet period", uploadManifestState{saved: old,
			written: now.Add(-interruptedQuietPeriod - time.Second), now: now}, ""},
		{"a chunk dated ahead of S3's clock", uploadManifestState{saved: old, written: now.Add(time.Minute), now: now},
			"an object under it was written 0s ago"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.st.refusal("u")
			if tc.want == "" {
				assert.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
		})
	}
	var none *uploadManifestState
	assert.NoError(t, none.refusal("u"), "a nil state is an upload with a final manifest")
}
