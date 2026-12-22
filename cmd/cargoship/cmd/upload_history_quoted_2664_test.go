package cmd

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
)

// TestUploadHistoryLocation_QuotedSpellingIsAPath pins #2664's review through
// the commands: a quoted cost_control.upload_history_location: "off" or "yes"
// is the path "off" or "yes" (#2618), so it is resolved as any relative path
// is. cost history refuses it with exit 2 and names it, and the history is
// neither turned off nor sent to the default file. A plain off or yes is the
// boolean, which CARGOSHIP_UPLOAD_HISTORY's spellings (#2664) don't change.
func TestUploadHistoryLocation_QuotedSpellingIsAPath(t *testing.T) {
	for _, tc := range []struct {
		value, path string
	}{
		{`"off"`, "off"},
		{`'off'`, "off"},
		{`"yes"`, "yes"},
	} {
		t.Run(tc.value, func(t *testing.T) {
			configHome(t, "cost_control:\n  upload_history_location: "+tc.value+"\n")
			t.Setenv(cost.UploadHistoryEnv, "")

			store, err := uploadHistoryStore()
			require.Error(t, err, "upload_history_location: %s read as a store (enabled %v)", tc.value, store.Enabled())
			assert.True(t, errors.Is(err, ErrUsage), "not a usage error: %v", err)
			assert.Contains(t, err.Error(), `"`+tc.path+`" is a relative path`)

			out, err := runRootAll(t, "cost", "history")
			require.Error(t, err, "cost history ran with upload_history_location: %s:\n%s", tc.value, out)
			assert.Equal(t, 2, ExitCode(err), "exit code for %v", err)
			assert.NotContains(t, out, "disabled", "the history was read as turned off")
		})
	}

	t.Run("plain off and yes are the boolean", func(t *testing.T) {
		configHome(t, "cost_control:\n  upload_history_location: off\n")
		t.Setenv(cost.UploadHistoryEnv, "")
		store, err := uploadHistoryStore()
		require.NoError(t, err)
		assert.False(t, store.Enabled(), "plain off")

		configHome(t, "cost_control:\n  upload_history_location: yes\n")
		t.Setenv(cost.UploadHistoryEnv, "")
		store, err = uploadHistoryStore()
		require.NoError(t, err)
		require.True(t, store.Enabled(), "plain yes")
		require.NoError(t, store.Append(&cost.UploadOutcome{UploadID: "u"}))
		_, err = os.Stat(filepath.Join(os.Getenv("XDG_DATA_HOME"), "cargoship", "upload_history.json"))
		assert.NoError(t, err, "plain yes didn't write the default file")
	})
}
