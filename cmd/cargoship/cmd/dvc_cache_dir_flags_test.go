package cmd

import (
	"bytes"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestDVCCacheDirFlagsAreDeprecated pins #1188: `dvc export --cache-dir` and
// `upload --dvc-cache-dir` were accepted and only set a field on the in-memory
// manifest, which neither command writes back. Nothing reads that field, so
// the flags had no effect at all. They are deprecated: still accepted, hidden
// from help, and each use says it does nothing.
func TestDVCCacheDirFlagsAreDeprecated(t *testing.T) {
	export, _, err := NewDVCCmd().Find([]string{"export"})
	require.NoError(t, err)
	for _, tc := range []struct {
		cmd  *cobra.Command
		flag string
	}{
		{export, "cache-dir"},
		{NewUploadCmd(), "dvc-cache-dir"},
	} {
		t.Run(tc.flag, func(t *testing.T) {
			var out bytes.Buffer
			tc.cmd.SetOut(&out)
			tc.cmd.SetErr(&out)
			require.NoError(t, tc.cmd.ParseFlags([]string{"--" + tc.flag, "/somewhere/cache"}))
			assert.Contains(t, out.String(), "--"+tc.flag+" has been deprecated", "--%s was accepted and ignored without a word", tc.flag)
			assert.Contains(t, out.String(), "no effect")

			f := tc.cmd.Flags().Lookup(tc.flag)
			require.NotNil(t, f, "--%s must still be accepted", tc.flag)
			assert.True(t, f.Hidden, "--%s must be hidden from help", tc.flag)
		})
	}
}
