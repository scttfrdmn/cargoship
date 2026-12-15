package cmd

import (
	"bytes"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// leftOutWords are the words for a file a run found but couldn't store as it
// was (#1766), which --exclude's help can't use for the paths it keeps from
// the scan.
var leftOutWords = []string{"leave out", "leaves out", "left out"}

// TestHelp_ExcludeDoesntSayLeaveOut pins docs review 6's follow-up to #2322:
// since v0.53.0 a file "left out" is one a run found but couldn't store as it
// was, which exits 1 (#1766), so --exclude's help can't call the paths it
// keeps from the scan "left out" too. `sync --exclude` said "Leave out paths
// matching this pattern", and sync's long help "--exclude leaves out the
// paths a pattern matches" and "backs up what it left out".
func TestHelp_ExcludeDoesntSayLeaveOut(t *testing.T) {
	seen := 0
	var walk func(c *cobra.Command)
	walk = func(c *cobra.Command) {
		c.Flags().VisitAll(func(f *pflag.Flag) {
			if f.Name != "exclude" {
				return
			}
			seen++
			for _, w := range leftOutWords {
				assert.NotContains(t, strings.ToLower(f.Usage), w, "%q --exclude help", c.CommandPath())
			}
		})
		for _, para := range strings.Split(c.Long, "\n\n") {
			if !strings.Contains(para, "--exclude") {
				continue
			}
			for _, w := range leftOutWords {
				assert.NotContains(t, strings.ToLower(para), w, "%q long help on --exclude", c.CommandPath())
			}
		}
		for _, sub := range c.Commands() {
			walk(sub)
		}
	}
	walk(NewRootCmd(&bytes.Buffer{}))
	require.NotZero(t, seen, "no command has an --exclude flag")
}
