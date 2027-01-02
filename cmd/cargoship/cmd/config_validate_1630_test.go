package cmd

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestConfigValidate_CountsUnreadKeysAndTicksOnlyReadOnes pins #1630, the
// issue's repro: a file setting metrics.enabled, which nothing reads, was
// listed as unread and then summed up as "Warnings: 0", and the output ticked
// ✅ beside cargohold defaults the file never set and no command reads. Each
// unread key became a counted warning, shown with ℹ️ and "(not read)". Since
// #3171 the file is refused, exit 2, counted as an error that names the key,
// with nothing ticked; a file of read keys ticks only them.
func TestConfigValidate_CountsUnreadKeysAndTicksOnlyReadOnes(t *testing.T) {
	configHome(t, "aws:\n  region: eu-west-2\nmetrics:\n  enabled: true\n")
	out, err := runRootAll(t, "config", "--validate")
	require.Error(t, err, out)
	assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
	assert.Contains(t, out, "Errors: 1", "the refusal is a counted error:\n%s", out)
	assert.Contains(t, out, "metrics.enabled (line 4)", "the error names the key")
	assert.NotContains(t, out, "✅", "a refused file has nothing ticked:\n%s", out)
	assert.NotContains(t, out, "(not read)")

	configHome(t, "aws:\n  region: eu-west-2\n")
	out, err = runRootAll(t, "config", "--validate")
	require.NoError(t, err, out)
	checks, _, _ := strings.Cut(out, "Validation Summary:")
	for _, line := range strings.Split(checks, "\n") {
		if !strings.Contains(line, "✅") {
			continue
		}
		for _, unreadLabel := range []string{"Max Concurrency", "Chunk Size", "Compression", "Adaptive Sizing",
			"Enabled", "Namespace", "Level", "Shard Count", "Shard Strategy"} {
			if strings.Contains(line, unreadLabel+":") {
				t.Errorf("a key no command reads is ticked: %q", line)
			}
		}
	}
	// #2217: the cargohold defaults the file doesn't set aren't listed.
	assert.NotContains(t, out, "(not read)")
	assert.Contains(t, out, "✅ Region: eu-west-2", "a key a command reads is still ticked")
}
