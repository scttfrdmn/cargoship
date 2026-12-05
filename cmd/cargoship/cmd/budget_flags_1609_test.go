package cmd

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestBudgetSet_InfiniteLimitIsAUsageError pins #1609 (2): validateBudgetFlags
// refused NaN and negative limits but not ±Inf (strconv reads "inf",
// "+Inf" and "infinity"), so `budget set --cost inf` got past the flag checks
// and failed when the store was written, with exit 1 and a JSON encoding
// error. It is a usage error, exit 2, before the store is touched.
func TestBudgetSet_InfiniteLimitIsAUsageError(t *testing.T) {
	def := budgetStoreHome(t, "")
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"budget", "set", "p1", "--cost", "inf"}, "--cost must be finite"},
		{[]string{"budget", "set", "p1", "--volume", "+Inf"}, "--volume must be finite"},
		{[]string{"budget", "set", "--global", "--cost", "infinity"}, "--cost must be finite"},
		{[]string{"budget", "set", "--global", "--volume", "Inf"}, "--volume must be finite"},
		{[]string{"budget", "set", "p1", "--cost", "-inf"}, "--cost must be 0 (unlimited) or more"},
		{[]string{"budget", "set", "p1", "--cost-alert", "inf"}, "--cost-alert must be between 0.0 and 1.0"},
	} {
		t.Run(tc.args[len(tc.args)-2]+" "+tc.args[len(tc.args)-1], func(t *testing.T) {
			err := runForError(t, tc.args...)
			require.Error(t, err)
			assert.Equal(t, ExitUsage, ExitCode(err), "a mistake in the command line exits %d: %v", ExitUsage, err)
			assert.Contains(t, err.Error(), tc.want)
			assert.NotContains(t, err.Error(), "json")
		})
	}
	assert.NoFileExists(t, def, "the store isn't written")
}
