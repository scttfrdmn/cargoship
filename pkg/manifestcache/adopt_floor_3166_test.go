package manifestcache

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/floor"
)

// TestAdopt_LeavesAnEntryTheFloorRefuses pins #3166 review round 3: Adopt
// moved an entry the format floor refuses, rewritten under its new key, and
// the cycle then refused the entry there, a file it had written itself.
// Adopt refuses it now, with the refusal every read of it makes, and leaves
// it as it is, where it is, before it takes the lock, whose file it would
// create.
func TestAdopt_LeavesAnEntryTheFloorRefuses(t *testing.T) {
	for _, tc := range []struct {
		name, mark string
		want       error
	}{
		{"v0.57.0", "", floor.ErrBelow},
		{"a later release", "v0.59", floor.ErrNewer},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newTestStore(t)
			from, to := keysAsWrittenAndAbsolute()
			writeRawEntry(t, s, from, func(e *Entry) { e.Floor = tc.mark })
			src := filepath.Join(s.Dir(), from.filename())
			before, err := os.ReadFile(src) // #nosec G304 -- the test's own file
			require.NoError(t, err)

			moved, err := s.Adopt(from, to)
			require.ErrorIs(t, err, tc.want)
			assert.False(t, moved)
			assert.Contains(t, err.Error(), "manifestcache: the entry "+src+": ", "the refusal names the file")

			after, err := os.ReadFile(src) // #nosec G304 -- the test's own file
			require.NoError(t, err, "the entry is where it was")
			assert.Equal(t, string(before), string(after), "and as it was")
			assert.NoFileExists(t, filepath.Join(s.Dir(), to.filename()), "nothing is written under to")
			assert.NoFileExists(t, s.entryLockPath(to), "nor to's lock file")
		})
	}
}
