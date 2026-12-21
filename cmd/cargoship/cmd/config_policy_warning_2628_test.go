package cmd

import (
	"bytes"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/config"
)

// listedUnder returns the keys out lists, one "  - key" line each, under the
// line that ends with heading.
func listedUnder(out, heading string) []string {
	var keys []string
	in := false
	for _, l := range strings.Split(out, "\n") {
		switch {
		case strings.HasSuffix(l, heading):
			in = true
		case in && strings.HasPrefix(l, "  - "):
			keys = append(keys, strings.TrimPrefix(l, "  - "))
		default:
			in = false
		}
	}
	return keys
}

// TestRefusedPolicyKeys_AreNotCalledInert pins #2628: the security policy
// keys nothing enforces stop every writer, exit 2 (#2318, #2330), but each
// run's warning of unread keys, and config --validate's list of them, said
// they "have no effect"; then the same run refused. They are left out of
// those lists now, and warned of as what they are: refused by the writers,
// run without by the other commands.
func TestRefusedPolicyKeys_AreNotCalledInert(t *testing.T) {
	for _, c := range filePolicyConfigs {
		t.Run(c.key, func(t *testing.T) {
			path := unparseableConfigHome(t, c.yaml+"metrics:\n  enabled: true\n")
			s, err := config.ReadFileSettings(path)
			require.NoError(t, err)

			var warned bytes.Buffer
			warnUnreadConfigKeys(&warned, s)
			for _, l := range strings.Split(strings.TrimSpace(warned.String()), "\n") {
				if _, keys, ok := strings.Cut(l, "so they have no effect: "); ok {
					assert.NotContains(t, keys, c.key, "a key the writers refuse isn't said to have no effect")
					assert.Contains(t, keys, "metrics.enabled", "a key nothing reads still is")
				}
			}
			assert.Contains(t, warned.String(), "Warning: "+path+" sets "+c.key+", a security policy nothing enforces: "+
				writerCommands+" refuse to run with it, and the other commands run without it. Remove it from the file",
				"the key is warned of as what it is")

			out, err := runRootAll(t, "config", "--validate")
			require.Error(t, err, out)
			assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
			assert.Equal(t, []string{"metrics.enabled"}, listedUnder(out, "doesn't read (no effect):"),
				"config --validate doesn't list it as having no effect:\n%s", out)
			assert.Equal(t, []string{c.key}, listedUnder(out, "which "+writerCommands+" refuse to run with:"),
				"it is listed as what it is:\n%s", out)
		})
	}

	t.Run("the six-class default an older setup wrote", func(t *testing.T) {
		path := unparseableConfigHome(t, oldSetupFile(oldSetupClasses...)+"metrics:\n    enabled: true\n")
		s, err := config.ReadFileSettings(path)
		require.NoError(t, err)
		var warned bytes.Buffer
		warnUnreadConfigKeys(&warned, s)
		note, _, _ := strings.Cut(warned.String(), "\n")
		assert.Contains(t, note, "six-class default")
		assert.NotContains(t, note, "no effect", "the list refuses GLACIER_IR, so it isn't said to have no effect")
		assert.Contains(t, note, "a write to GLACIER_IR is refused")

		out, err := runRootAll(t, "config", "--validate")
		require.NoError(t, err, out)
		assert.Equal(t, []string{"metrics.enabled"}, listedUnder(out, "doesn't read (no effect):"),
			"nor is it listed as having none:\n%s", out)
	})
}
