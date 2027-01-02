package manifestcache

import (
	"os"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/keep"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// keptThenRemoved3170 pins that a Save of m over k's entry, one a read
// refuses that isn't this release's own older form, keeps it as it is,
// stamp or none (#3170 review, round 3): it was written over. It then
// removes the entry, the way on, so the next Save writes one anew.
func keptThenRemoved3170(t *testing.T, s *Store, k Key, m *manifest.Manifest) {
	t.Helper()
	path := s.EntryPath(k)
	before, err := os.ReadFile(path) // #nosec G304 -- a test's own temp file
	require.NoError(t, err)
	require.ErrorIs(t, s.Save(k, m, "test"), keep.ErrKept)
	require.ErrorIs(t, s.Save(k, m, "test", WithStamp(manifest.ObjectStamp{Key: "k", Size: 1, ETag: `"e"`})),
		keep.ErrKept, "a stamp writes over this release's own older form alone")
	after, err := os.ReadFile(path) // #nosec G304 -- a test's own temp file
	require.NoError(t, err)
	require.Equal(t, before, after, "kept as it is")
	require.NoError(t, os.Remove(path), "the way on")
}
