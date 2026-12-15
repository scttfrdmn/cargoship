package cmd

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestCreateUpload_ShardsRange pins #1440: create upload refused a --shards
// under 1 (#1464) but took any count above it. The pipeline makes a channel
// and two upload workers for each shard, so a huge count ran out of memory
// once the upload began, and upload's --shard-count stops at 32. A count
// outside 1-32 is a usage error (exit 2) now, refused before anything reaches
// S3.
func TestCreateUpload_ShardsRange(t *testing.T) {
	src := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(src, "a.txt"), []byte("cargoship-test\n"), 0o600))

	for _, n := range []string{"-1", "0", "33", "1000"} {
		t.Run("refused "+n, func(t *testing.T) {
			fake := configHome(t, "") // a fake S3 endpoint, so nothing reaches AWS
			out, err := runRootAll(t, "create", "upload", src, "--bucket", "b", "--shards", n)
			require.Error(t, err, out)
			assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
			assert.Contains(t, err.Error(), "--shards must be 1-32 (got "+n+")")
			assert.Empty(t, fake.seen(), "a refused --shards reached S3")
		})
	}
	for _, n := range []string{"1", "32"} {
		t.Run("taken "+n, func(t *testing.T) {
			configHome(t, "") // the fake answers 403, so the upload fails past the check
			out, err := runRootAll(t, "create", "upload", src, "--bucket", "b", "--shards", n)
			if err != nil {
				assert.NotEqual(t, ExitUsage, ExitCode(err), "%v\n%s", err, out)
				assert.NotContains(t, err.Error(), "--shards")
			}
		})
	}
}
