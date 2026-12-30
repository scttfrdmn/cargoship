package cmd

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestConfigValidate_AQuotedBooleanStray_3077 pins #3077's sixth review, 2,
// through config --validate: a quoted boolean stray at the value its
// section reads passes, exit 0, with a note that the quotes would be
// refused there; one that differs is refused, exit 2, saying to write it
// unquoted under its section.
func TestConfigValidate_AQuotedBooleanStray_3077(t *testing.T) {
	const aws = "aws:\n  region: us-east-1\n"
	for _, text := range []string{aws + "  require_encryption: \"false\"\n", aws + "  sse_encryption: \"true\"\n"} {
		configHome(t, text)
		out, err := runRootAll(t, "config", "--validate")
		require.NoError(t, err, "config --validate refused a quoted stray at the value read:\n%s", out)
		assert.Contains(t, out, "write it unquoted under")
	}
	configHome(t, aws+"  require_encryption: \"true\"\n")
	out, err := runRootAll(t, "config", "--validate")
	require.Error(t, err, "config --validate passed a quoted stray that differs:\n%s", out)
	assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
	assert.Contains(t, err.Error()+out, "is \"true\", quoted, a key of security, not aws")
	assert.Contains(t, err.Error()+out, "write it unquoted under security")
}
