package cmd

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestBenchmark_RefusesASizeThatIsNoSize pins #2948: parseBytes read --size
// with fmt.Sscanf("%f%s"), which takes Inf and NaN, and the guard refused only
// a size of zero or less. Converting +Inf, NaN or a size over what an int64
// holds to an int64 is implementation-defined: amd64 gives the least int64,
// which the guard refused, but arm64 gives the most, and make panicked or the
// machine ran out of memory. Each is now refused before it is converted, so on
// every GOARCH, as a usage error.
func TestBenchmark_RefusesASizeThatIsNoSize(t *testing.T) {
	const notASize = "not a number and a unit"
	for _, tc := range []struct{ size, why string }{
		// Without a unit, Sscanf stopped short, so these were refused.
		{"inf", notASize},
		{"+inf", notASize},
		{"nan", notASize},
		// With one, they were not.
		{"infMB", "not a finite number"},
		{"+infMB", "not a finite number"},
		{"-infGB", "not a finite number"},
		{"nanKB", "not a finite number"},
		{"1e30MB", "more than 1TB"},
		{"9e18TB", "more than 1TB"},
		{"1.5TB", "more than 1TB"},
		{"-1MB", "zero or less"},
		{"0.5B", "less than one byte"},
	} {
		t.Run(tc.size, func(t *testing.T) {
			// Refused before it is converted: before #2948, arm64 took
			// infMB for the most an int64 holds.
			n, err := parseBytes(tc.size)
			require.Error(t, err, "parseBytes(%q) = %d", tc.size, n)

			out, err := runRootOut(t, "benchmark", "--size", tc.size)
			require.Error(t, err)
			assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
			assert.Contains(t, err.Error(), fmt.Sprintf("invalid --size %q: %s", tc.size, tc.why))
			assert.Empty(t, out, "nothing is generated or printed")
		})
	}

	// 1TB, the bound, is a size, though no test generates it.
	n, err := parseBytes("1TB")
	require.NoError(t, err)
	assert.Equal(t, int64(1)<<40, n)
}
