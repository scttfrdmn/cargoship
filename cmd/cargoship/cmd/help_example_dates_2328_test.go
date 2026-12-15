package cmd

import (
	"bytes"
	"regexp"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// pastOnlyTimeInExample is a time an example passes to a flag that refuses
// one after now: `budget entry close|reattribute --at`, and `budget reconcile
// --moved-at UPLOAD=TIME` and `--attribute UPLOAD:CLASS=TIME`. The date is
// the submatch.
var pastOnlyTimeInExample = regexp.MustCompile(`--(?:at|moved-at|attribute)[ =]\S*?(\d{4}-\d{2}-\d{2})`)

// TestHelp_ExampleTimesAreNotInTheFuture pins #2328 (docs review 6, P2-3):
// the examples of `budget entry` and `budget reconcile` passed 2027-01-31 to
// --at, --moved-at and --attribute, which refuse a time after now (exit 2,
// "is after now"), so an example copied from the help failed. Each such
// time in a command's examples must be today or earlier.
func TestHelp_ExampleTimesAreNotInTheFuture(t *testing.T) {
	today := time.Now().UTC().Truncate(24 * time.Hour)
	seen := 0
	var walk func(c *cobra.Command)
	walk = func(c *cobra.Command) {
		for _, m := range pastOnlyTimeInExample.FindAllStringSubmatch(c.Example+"\n"+c.Long, -1) {
			day, err := time.Parse(time.DateOnly, m[1])
			require.NoError(t, err, "%q example %q", c.CommandPath(), m[0])
			assert.False(t, day.After(today), "%q example %q is after today, so it is refused", c.CommandPath(), m[0])
			seen++
		}
		for _, sub := range c.Commands() {
			walk(sub)
		}
	}
	walk(NewRootCmd(&bytes.Buffer{}))
	require.NotZero(t, seen, "no example passes a time to --at, --moved-at or --attribute: the pattern no longer matches")
}
