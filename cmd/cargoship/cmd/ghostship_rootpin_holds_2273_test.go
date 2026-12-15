package cmd

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/sourcefs"
)

// TestRootPin_Holds pins #2273's check of the handle a cycle reads its watch
// path through: opened as the cycle starts, it must be of the directory the
// check of the watch path found, by its own identity, whatever the path
// names by then.
func TestRootPin_Holds(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(t *testing.T, base, docs string) // between the check and the open
		want   string                                // the refusal, "" for none
	}{
		{"the directory checked", func(*testing.T, string, string) {}, ""},
		{"a directory above it swapped for a link", func(t *testing.T, base, _ string) {
			newLinkSwap2273(t, base, "share", "other").swap()
		}, "is another directory than the one this cycle checked"},
		{"the watch path swapped for a link", func(t *testing.T, base, _ string) {
			newLinkSwap2273(t, base, filepath.Join("share", "docs"), filepath.Join("other", "docs")).swap()
		}, "is another directory than the one this cycle checked"},
		{"gone", func(t *testing.T, _, docs string) {
			require.NoError(t, os.Rename(docs, docs+".old"))
		}, "can't be read now ("},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base, docs := handleTree2273(t)
			pin := pinRoot(docs, docs)
			tc.change(t, base, docs)
			root := sourcefs.Open(docs)
			t.Cleanup(func() { assert.NoError(t, root.Close()) })
			err := pin.holds(root)
			if tc.want == "" {
				assert.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), "watch path "+docs+" "+tc.want)
			assert.Contains(t, err.Error(), "so the cycle stopped "+rootAtOpen+" (#2206)")
		})
	}

	t.Run("unreadable at the check", func(t *testing.T) {
		missing := filepath.Join(t.TempDir(), "missing")
		pin := pinRoot(missing, missing)
		gone := sourcefs.Open(missing)
		assert.NoError(t, pin.holds(gone), "and still: the scan names it (#705)")
		require.NoError(t, os.Mkdir(missing, 0o750))
		made := sourcefs.Open(missing)
		t.Cleanup(func() { assert.NoError(t, made.Close()) })
		err := pin.holds(made)
		require.Error(t, err, "a directory the check didn't see isn't read")
		assert.Contains(t, err.Error(), "can be read now, though it couldn't when this cycle checked it")
	})
}
