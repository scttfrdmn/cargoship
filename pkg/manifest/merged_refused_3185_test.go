package manifest

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestBatchRestore_CountsTheMergedFilesItRefuses_3185 pins round 7 of
// #3185: RestoreStats.MergedRefused is the write's own count of the files a
// prune before v0.52.0 merged into the version that it refused, unread, as
// the read of the manifest couldn't tell they are the dataset's
// (CompactedRootRefused). restore jobs download's ready text takes its
// count from it, as no list made before the write can: the write asks the
// destination again, and the destination can change in between. A merged
// file --skip-existing keeps isn't refused, and one it kept when the
// download judged its reads, gone since, is.
func TestBatchRestore_CountsTheMergedFilesItRefuses_3185(t *testing.T) {
	const merged = "/src/data.bin"
	for _, tc := range []struct {
		name    string
		there   bool // data.bin is at the destination when the write runs
		kept    bool // --skip-existing kept it when the download judged its reads (SetKeptTargets)
		refused int64
	}{
		{name: "written", refused: 1},
		{name: "kept by --skip-existing", there: true, kept: true},
		{name: "kept, then gone", kept: true, refused: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			denied := errors.New("AccessDenied")
			m := compacted2689()
			markCompactedAncestors(context.Background(), &treeLister{err: denied}, "b", m.Prefix, m)
			dest := t.TempDir()
			if tc.there {
				require.NoError(t, os.WriteFile(filepath.Join(dest, "data.bin"), []byte("cargoship-test 3185"), 0o600))
			}
			se := NewSelectiveExtractor(m, nil, 0).SetExisting(ExistingSkip)
			require.Len(t, se.CompactedRootRefused([]string{merged}), 1, "a merged file its read couldn't check")
			if tc.kept {
				se.SetKeptTargets([]string{merged})
			}
			stats, err := se.BatchRestore(restoreCtx(t), []string{merged}, dest)
			require.NoError(t, err)
			assert.Equal(t, tc.refused, stats.MergedRefused, "%v", stats.Errors)
			assert.Equal(t, tc.refused, stats.Failed, "%v", stats.Errors)
			assert.Zero(t, stats.KeptGone, "a merged file gone since fails as merged")
			if tc.refused > 0 {
				require.Len(t, stats.Errors, 1)
				assert.Contains(t, stats.Errors[0], "/src/data.bin: can't read the files of upload v1")
			}
		})
	}
}
