package manifestcache

import (
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/keep"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// replacedByAStamp3170 pins what a Save of m does over k's entry, one whose
// view a read refuses, this release's own older form of the entry or a
// damaged one (#3170 review, round 4, rule C): a Save with no stamp, no
// sound replacement, keeps it as it is, and says so (round 3); a Save with
// S3's stamp of m's manifest, a sound replacement, writes over it, and
// notes that, once (TakeReplaced). Round 3 kept it from the stamped Save
// too, so a writer that can't read its manifests never replaced it.
func replacedByAStamp3170(t *testing.T, s *Store, k Key, m *manifest.Manifest) {
	t.Helper()
	path := s.EntryPath(k)
	before, err := os.ReadFile(path) // #nosec G304 -- a test's own temp file
	require.NoError(t, err)
	require.ErrorIs(t, s.Save(k, m, "test"), keep.ErrKept, "a Save with no stamp is no sound replacement")
	after, err := os.ReadFile(path) // #nosec G304 -- a test's own temp file
	require.NoError(t, err)
	require.Equal(t, before, after, "kept as it is")
	require.Empty(t, s.TakeReplaced(k))

	require.NoError(t, s.Save(k, m, "test", WithStamp(manifest.ObjectStamp{Key: "k", Size: 1, ETag: `"e"`})),
		"a stamped Save writes over this release's own older form of the entry, and a damaged one")
	notes := s.TakeReplaced(k)
	require.Len(t, notes, 1, "and notes it, once")
	assert.Contains(t, notes[0], "replaced the manifest cache entry, "+path+", which was ")
	assert.Empty(t, s.TakeReplaced(k), "the note is taken once")
	_, err = s.LoadIdentity(k)
	require.NoError(t, err, "the entry is the stamped Save's")
}
