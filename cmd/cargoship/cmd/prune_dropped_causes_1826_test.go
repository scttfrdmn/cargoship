package cmd

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestDroppedFiles_NamesEveryCauseOfADroppedFile pins #1826 review round 2
// (F3). The refusal named sync --force and a ghostship cycle's two cache
// causes, but a full version is uploaded in place of a chain of two source
// roots (#1870), or of a version compacted from one, or of a chain with
// legacy chunks (#1642), and on a version that records a relative root
// (#1782, #1803), as the troubleshooting row says. A dataset that forks drops
// a file with no full version at all (#1019): two agents under one writer id,
// or two syncs that overlapped, each built a version on v1, and a keep-last 1
// keeps one of them and removes the file only the other holds.
func TestDroppedFiles_NamesEveryCauseOfADroppedFile(t *testing.T) {
	_, err := pruneDrops(t, []*manifest.Manifest{
		syncVersion(1, "", false, []string{"a.txt", "b.txt"}),
		syncVersion(2, "", false, []string{"a.txt"}),
	}, 1)
	require.Error(t, err)
	for _, want := range []string{
		"sync --force",
		"in place of a chain of two source roots, or of a version compacted from one,",
		"or of a chain with legacy chunks",
		"a ghostship cycle on a version that records a relative root",
		"cached version was deleted",
		"can't be re-validated",
	} {
		assert.Contains(t, err.Error(), want)
	}

	v2a := syncVersion(2, "u1", false, []string{"b.txt"})
	v2b := syncVersion(3, "u1", false, []string{"c.txt"})
	v2b.VersionOrdinal = 2
	_, err = pruneDrops(t, []*manifest.Manifest{syncVersion(1, "", false, []string{"a.txt"}), v2a, v2b}, 1)
	require.Error(t, err, "the prune removes one fork, and the file only it holds")
	t.Log(err)
	assert.NotEqual(t, strings.Contains(err.Error(), "b.txt"), strings.Contains(err.Error(), "c.txt"),
		"it names the file of the fork it removes")
	assert.Contains(t, err.Error(), "A dataset that forked drops such files with no full version: two agents under one "+
		"writer id, or two syncs that overlapped, each built a version on the same one")
}
