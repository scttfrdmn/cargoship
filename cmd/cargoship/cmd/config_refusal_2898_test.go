package cmd

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestConfigRefusal_SaysConfigEditIsTheOneThatOpensIt pins #2898: for a
// file the commands refuse, a quoted boolean, config --show and --validate
// said "every command but config refuses to run with it", though both
// refuse it themselves, exit 2. config --edit is the one that opens it.
func TestConfigRefusal_SaysConfigEditIsTheOneThatOpensIt(t *testing.T) {
	for _, mode := range []string{"--show", "--validate"} {
		t.Run(mode, func(t *testing.T) {
			configHome(t, "security:\n  require_encryption: \"yes\"\n")
			out, err := runRootAll(t, "config", mode)
			require.Error(t, err, out)
			assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
			assert.NotContains(t, err.Error(), "every command but config refuses")
			assert.Contains(t, err.Error(), "every command but config --edit refuses to run with it")
		})
	}
}
