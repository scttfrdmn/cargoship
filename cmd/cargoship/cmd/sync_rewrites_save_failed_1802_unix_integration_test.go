//go:build integration && unix

package cmd

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// readOnlyCache makes p's manifest cache directory read-only until the test
// ends, or until the func it returns is called, so a write to it fails.
func readOnlyCache(t *testing.T, p syncRunParams) (restore func()) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("root writes to a read-only directory")
	}
	dir := p.manifestCache.Dir()
	require.NoError(t, os.Chmod(dir, 0o500))
	restore = func() { require.NoError(t, os.Chmod(dir, 0o700)) }
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	return restore
}

// TestRunOneSync_ARewriteRecordThatCantBeSavedSaysSo pins #1802 item 2: both
// of checkRewrites' warnings of a record of rewritten versions it couldn't
// save. A cycle that built on a rewritten version and couldn't record what
// it listed of it is the only word that a later cycle can't see a loss of
// that version. One that couldn't drop a version the dataset no longer reads
// says it drops it next cycle, which it then does.
func TestRunOneSync_ARewriteRecordThatCantBeSavedSaysSo(t *testing.T) {
	ctx := context.Background()

	t.Run("what a cycle listed of a rewritten version", func(t *testing.T) {
		e := newUploadEmulator(t)
		p, _, v1, _ := balancedWriter(t, e)
		restore := readOnlyCache(t, p)
		res, err := runOneSync(ctx, p)
		require.NoError(t, err)
		t.Logf("parent warning: %s", res.ParentWarning)
		require.True(t, res.NoChanges)
		assert.Contains(t, res.ParentWarning, v1)
		assert.Contains(t, res.ParentWarning, ". What this cycle listed of it wasn't recorded (")
		assert.Contains(t, res.ParentWarning, "), so a cycle after this one doesn't see a loss of it")
		restore()
		assert.Empty(t, recordedRewrites(t, p), "nothing was recorded")
	})

	t.Run("a version the dataset no longer reads", func(t *testing.T) {
		e := newUploadEmulator(t)
		p, src, v1, want := balancedWriter(t, e)
		res, err := runOneSync(ctx, p)
		require.NoError(t, err)
		require.True(t, res.NoChanges)
		require.Equal(t, []string{v1}, recordedRewrites(t, p))
		for _, name := range []string{"a.dat", "b.dat"} {
			want[name] = randomText(t, 5<<20+1<<19)
			touchFile(t, src, name, want[name], time.Now().Add(-time.Hour))
			res, err = runOneSync(ctx, p)
			require.NoError(t, err)
			require.False(t, res.NoChanges)
		}
		require.Equal(t, []string{v1}, recordedRewrites(t, p), "the dataset reads v1 until v3")

		restore := readOnlyCache(t, p)
		res, err = runOneSync(ctx, p)
		require.NoError(t, err)
		t.Logf("parent warning: %s", res.ParentWarning)
		require.True(t, res.NoChanges)
		assert.Contains(t, res.ParentWarning, "the record of the versions this writer found rewritten couldn't drop "+
			"the ones the dataset no longer reads (")
		assert.True(t, strings.HasSuffix(res.ParentWarning, "); they are dropped again next cycle"), res.ParentWarning)
		restore()
		require.Equal(t, []string{v1}, recordedRewrites(t, p), "the record couldn't be saved")

		res, err = runOneSync(ctx, p)
		require.NoError(t, err)
		assert.True(t, res.NoChanges)
		assert.Empty(t, res.ParentWarning)
		assert.Empty(t, recordedRewrites(t, p), "the next cycle drops it")
	})
}
