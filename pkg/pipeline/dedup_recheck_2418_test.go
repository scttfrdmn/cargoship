package pipeline

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestStatSource_ADedupOriginalRewrittenInPlaceIsSeen_2418 pins #2418 for
// #2309's check, untagged so Cross-Platform Smoke runs it on Windows (#2424
// review): the end-to-end test is integration-tagged. An original stored
// without a checksum is recorded by its size and modification time, which a
// same-size rewrite in place whose writer set the modification time back
// keeps, so RecheckOriginal compares the status change time of a stat after
// the upload (statSource) with the one the index recorded as it hashed the
// file (AddOpenedFile). On Windows both are FILE_BASIC_INFO's ChangeTime,
// which only changetime.Stat reads: with os.File.Stat at either call site
// there was none, the comparison was passed over, and the duplicates were
// recorded against the new bytes.
func TestStatSource_ADedupOriginalRewrittenInPlaceIsSeen_2418(t *testing.T) {
	root := t.TempDir()
	orig, copyOf := filepath.Join(root, "orig.dat"), filepath.Join(root, "copy.dat")
	for _, p := range []string{orig, copyOf} {
		require.NoError(t, os.WriteFile(p, []byte("cargoship-test 2418 the bytes hashed"), 0o600))
	}
	hashedAt := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	require.NoError(t, os.Chtimes(orig, hashedAt, hashedAt))
	requireChangeTime(t, orig)

	// Hashed as the scan hashes them (addToDedupIndex): the copy is a
	// duplicate, and gives the original's location.
	idx := manifest.NewFileDeduplicationIndex()
	idx.SetChangeTime(statusChangeTime) // as the pipeline's index records it
	var loc *manifest.FileLocation
	for _, p := range []string{orig, copyOf} {
		f, err := probeContainedSourceFile(root, p, "", nil)
		require.NoError(t, err)
		var isDup bool
		isDup, loc, err = idx.AddOpenedFile(f, p, -1, -1, "")
		require.NoError(t, f.Close())
		require.NoError(t, err)
		require.Equal(t, p == copyOf, isDup)
	}
	require.Equal(t, orig, loc.Path)

	info, err := statSource(root, orig, nil)
	require.NoError(t, err)
	assert.Empty(t, idx.RecheckOriginal(loc, info, nil), "an original as it was hashed is unchanged")

	waitForCtimeTick(t, orig)
	require.NoError(t, os.WriteFile(orig, []byte("cargoship-test 2418 the bytes stored"), 0o600))
	require.NoError(t, os.Chtimes(orig, hashedAt, hashedAt))
	info, err = statSource(root, orig, nil)
	require.NoError(t, err)
	require.Equal(t, loc.Size, info.Size(), "the rewrite keeps the size")
	require.True(t, info.ModTime().Equal(hashedAt), "the writer set the modification time back")
	change := idx.RecheckOriginal(loc, info, nil)
	t.Log(change)
	assert.Contains(t, change, "its status changed at ", "the rewrite is seen by its status change time")
}
