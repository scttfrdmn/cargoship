package cmd

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestCostEstimate_RefusesASizeThatIsNoSize pins #2881: `cost estimate
// --size -100GB` printed a negative cost and exited 0, and NaN, Inf and a
// size over what an int64 holds got through as well, their conversion to
// bytes undefined. Each is now a usage error, exit 2, before anything is
// priced or printed.
func TestCostEstimate_RefusesASizeThatIsNoSize(t *testing.T) {
	for _, tc := range []struct{ size, want string }{
		{"-100GB", `invalid --size: "-100GB" is zero or less`},
		{"0", `invalid --size: "0" is zero or less`},
		{"0.5B", `invalid --size: "0.5B" is less than one byte`},
		{"NaN", `invalid --size: "NaN" is not a finite number`},
		{"inf", `invalid --size: "inf" is not a finite number`},
		{"-infGB", `invalid --size: "-infGB" is not a finite number`},
		{"8388608TB", `invalid --size: "8388608TB" is more than 9223372036854775807 bytes`},
	} {
		t.Run(tc.size, func(t *testing.T) {
			unparseableConfigHome(t, offlineConfig)
			out, err := runRootOut(t, "cost", "estimate", "--size", tc.size, "--region", "us-east-1")
			require.Error(t, err, "printed:\n%s", out)
			assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
			assert.Contains(t, err.Error(), tc.want)
			assert.Empty(t, out, "nothing is priced or printed")
		})
	}
}
