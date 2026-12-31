package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestLoadConfig_2958ShardStrategyInAnyCase pins #2958, 4:
// cargohold.shard_strategy was compared exactly, so HASH failed the config's
// validation, where --shard-strategy now takes it in any case. It is read in
// lower case.
func TestLoadConfig_2958ShardStrategyInAnyCase(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"HASH", "hash"}, {"Round-Robin", "round-robin"}, {"directory", "directory"},
	} {
		t.Run(tc.in, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "cfg.yaml")
			require.NoError(t, os.WriteFile(path, []byte(floored("cargohold:\n  shard_strategy: "+tc.in+"\n")), 0o600))
			m := NewManager()
			require.NoError(t, m.LoadConfig(path))
			assert.Equal(t, tc.want, m.GetConfig().CargoHold.ShardStrategy)
		})
	}

	path := filepath.Join(t.TempDir(), "cfg.yaml")
	require.NoError(t, os.WriteFile(path, []byte(floored("cargohold:\n  shard_strategy: Bogus\n")), 0o600))
	err := NewManager().LoadConfig(path)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid cargohold.shard_strategy")
}
