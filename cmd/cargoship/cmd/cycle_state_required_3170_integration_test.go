//go:build integration

package cmd

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestCycles_SaveWhatLoadStateRequires is the write-path half of #3170's
// required fields for the cycles: the resume state an interrupted `cargoship
// sync` cycle, and a ghostship agent's, reading S3 or on its manifest
// cache, saves reads back through resume.LoadState and the state
// summaries, which refuse a state that builds on a version and records no
// cycle. Each records its cycle, and the version it builds on.
// TestUpload_StateRecordsAllowMixedRoots is the upload's half.
func TestCycles_SaveWhatLoadStateRequires(t *testing.T) {
	for i, c := range syncCycles1773 {
		t.Run(c.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			_, parent, id := c.run(t, e, 3170+i)
			st, err := resume.LoadState(id)
			require.NoError(t, err)
			require.NotNil(t, st.Settings)
			assert.Contains(t, []string{resume.CycleSync, resume.CycleGhostship}, st.Settings.Cycle)
			assert.Equal(t, parent, st.Settings.PreviousUploadID)
			assert.Nil(t, st.Settings.AllowMixedRoots, "a cycle takes no --allow-mixed-roots")

			sum, err := resume.LoadStateSummary(id)
			require.NoError(t, err)
			assert.Equal(t, st.Settings.Cycle, sum.Cycle)
			_, skipped, err := resume.ListStateSummaries()
			require.NoError(t, err)
			for _, s := range skipped {
				assert.NotEqual(t, id, s.UploadID, "the list skips it: %v", s.Err)
			}
		})
	}
}
