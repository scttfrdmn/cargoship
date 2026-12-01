//go:build integration

package cmd

import (
	"fmt"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestGhostshipRun_ShardCountRange pins #1170: `ghostship run --shard-count`
// had none of the 1-100 validation sync got in #1154 (#1044). 0 silently
// became the pipeline default and an out-of-range count reached the pipeline;
// a negative one panicked sync with makeslice. Each is a usage error (exit 2)
// before anything is written. Against the emulator, so the unfixed command
// writes there and never reaches AWS.
func TestGhostshipRun_ShardCountRange(t *testing.T) {
	e := newUploadEmulator(t)
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test shard count\n"})
	for _, n := range []int{-1, 0, 101} {
		t.Run(strconv.Itoa(n), func(t *testing.T) {
			prefix := fmt.Sprintf("gs-shards-%d-%d", n, time.Now().UnixNano())
			out, err := runGhostship(t, "run", src, "s3://"+e.bucket+"/"+prefix, "--writer-id", "w1",
				"--shard-count", strconv.Itoa(n), "--once", "--ignore-budget", "--region", testRegion,
				"--manifest-cache-dir", t.TempDir())
			require.Error(t, err, "--shard-count %d must be refused:\n%s", n, out)
			assert.ErrorIs(t, err, ErrUsage)
			assert.Contains(t, err.Error(), "1-100")
			assert.Empty(t, e.keys(t, prefix), "nothing may be written")
		})
	}
}
