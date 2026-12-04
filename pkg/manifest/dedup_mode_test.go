package manifest

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestBatchRestore_DuplicateGetsItsOwnMode pins #1431: a --enable-dedup
// duplicate was written with the original member's mode, from its tar header,
// so a 0600 duplicate of a 0644 file restored world-readable. A duplicate that
// records a mode gets that one; one that records none (written before #1431)
// still gets the original's.
func TestBatchRestore_DuplicateGetsItsOwnMode(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows has no Unix permission bits to restore")
	}
	for _, framed := range []bool{false, true} {
		for _, targets := range [][]string{{dedupDup}, {dedupOrig, dedupDup}} {
			for _, recorded := range []bool{true, false} {
				name := fmt.Sprintf("framed=%v/targets=%d/recorded=%v", framed, len(targets), recorded)
				t.Run(name, func(t *testing.T) {
					fx := newDedupFixture(t, framed)
					want := os.FileMode(0o644) // the original's tar header mode
					if recorded {
						mode := uint32(0o600)
						fx.m.Files[len(fx.m.Files)-1].Mode = &mode
						want = 0o600
					}
					dest := t.TempDir()
					se := NewSelectiveExtractor(fx.m, &rangeDownloader{object: fx.object, honorRange: true}, 0)
					stats, err := se.BatchRestore(context.Background(), targets, dest)
					require.NoError(t, err)
					require.Equal(t, int64(len(targets)), stats.Restored, "reasons: %v", stats.Errors)

					fi, err := os.Stat(filepath.Join(dest, filepath.FromSlash(dedupDup)))
					require.NoError(t, err)
					assert.Equal(t, want, fi.Mode().Perm(), "the duplicate's mode")
					if len(targets) == 2 {
						fi, err := os.Stat(filepath.Join(dest, filepath.FromSlash(dedupOrig)))
						require.NoError(t, err)
						assert.Equal(t, os.FileMode(0o644), fi.Mode().Perm(), "the original keeps its own mode")
					}
				})
			}
		}
	}
}
