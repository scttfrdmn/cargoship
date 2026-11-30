package cmd

import (
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestGhostshipRun_ShardCountIsCheckedFirst: the #1170 check comes before any
// AWS setup, in every mode, so an out-of-range count never reaches a client.
func TestGhostshipRun_ShardCountIsCheckedFirst(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
	}{
		{"flags", []string{"run", t.TempDir(), "s3://b/p", "--writer-id", "w1"}},
		{"config file", []string{"run", "--config", "missing.yaml"}},
		{"config url", []string{"run", "--config-url", "s3://b/base", "--writer-id", "w1", "--public-key", "missing.pem"}},
	} {
		for _, n := range []int{-1, 0, 101} {
			t.Run(tc.name+"/"+strconv.Itoa(n), func(t *testing.T) {
				_, err := runGhostship(t, append(tc.args, "--shard-count", strconv.Itoa(n), "--once")...)
				require.Error(t, err)
				assert.ErrorIs(t, err, ErrUsage)
				assert.Contains(t, err.Error(), "--shard-count must be 1-100")
			})
		}
	}
	// The bounds themselves are valid: a bad config file is what fails then.
	for _, n := range []int{1, 100} {
		_, err := runGhostship(t, "run", "--config", "missing.yaml", "--shard-count", strconv.Itoa(n), "--once")
		require.Error(t, err)
		assert.NotErrorIs(t, err, ErrUsage, "--shard-count %d is in range", n)
	}
}
