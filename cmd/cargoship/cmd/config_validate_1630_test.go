package cmd

import (
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// unreadKeyLine is a key config --validate lists as set and not read.
var unreadKeyLine = regexp.MustCompile(`(?m)^  - `)

// TestConfigValidate_CountsUnreadKeysAndTicksOnlyReadOnes pins #1630, the
// issue's repro: a file setting metrics.enabled, which nothing reads, was
// listed as unread and then summed up as "Warnings: 0", and the output ticked
// ✅ beside cargohold defaults the file never set and no command reads. Each
// unread key is now a counted warning, and a key no command reads is shown
// with ℹ️ and "(not read)", not ✅.
func TestConfigValidate_CountsUnreadKeysAndTicksOnlyReadOnes(t *testing.T) {
	configHome(t, "aws:\n  region: eu-west-2\nmetrics:\n  enabled: true\n")
	out, err := runRootAll(t, "config", "--validate")
	require.NoError(t, err, out)

	checks, _, _ := strings.Cut(out, "Validation Summary:")
	unread := len(unreadKeyLine.FindAllString(checks, -1))
	require.Equal(t, 1, unread, "metrics.enabled is listed as unread:\n%s", out)
	want := len(warnLine.FindAllString(checks, -1)) + unread
	assert.Contains(t, out, "Warnings: "+strconv.Itoa(want), "each ⚠️ check line and each unread key is a counted warning:\n%s", out)
	assert.Contains(t, out, "metrics.enabled", "the warning names the key")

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
	for _, want := range []string{"Shard Count: 10 (not read)", "Enabled: true (not read)"} {
		assert.Contains(t, out, want)
	}
	assert.Contains(t, out, "✅ Region: eu-west-2", "a key a command reads is still ticked")
}
