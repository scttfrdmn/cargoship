package manifest

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestDroppedPaths_ComparesFilesUnderEachRoot pins #1803's review round 2: a
// file is the path a restore writes it at, under its version's root. A
// ghostship agent before v0.52.0 recorded "./src" with its files under
// "src/". The agent now backs up "/abs/src", so the full version of the
// dataset its first changed cycle uploads holds the same files under
// "/abs/src/". Compared whole, every one of the older version's paths was
// dropped, and a prune that kept only the full version was refused.
func TestDroppedPaths_ComparesFilesUnderEachRoot(t *testing.T) {
	no := tracked(false)
	for _, c := range []struct {
		name           string
		oldRoot, older string // the pruned version's root and the prefix of its files
		newRoot, newer string // the kept version's
		want           []string
	}{
		{"./src, then /abs/src", "./src", "src/", "/abs/src", "/abs/src/", []string{"src/c"}},
		{"src/, then /abs/src", "src/", "src/", "/abs/src", "/abs/src/", []string{"src/c"}},
		{"../src, then /abs/src", "../src", "../src/", "/abs/src", "/abs/src/", []string{"../src/c"}},
		{"/abs/./src, then /abs/src", "/abs/./src", "/abs/src/", "/abs/src", "/abs/src/", []string{"/abs/src/c"}},
		{"one root", "/abs/src", "/abs/src/", "/abs/src", "/abs/src/", []string{"/abs/src/c"}},
		{"no root recorded", "", "src/", "", "/abs/src/", []string{"src/a", "src/c"}},
	} {
		v1 := datasetVersion(1, "", no, []FileEntry{fileEntry(c.older+"a", "uploads/u1/files/d1a", 1), fileEntry(c.older+"c", "uploads/u1/files/d1c", 1)})
		v1.SourcePath = c.oldRoot
		v2 := datasetVersion(2, "", no, []FileEntry{fileEntry(c.newer+"a", "uploads/u2/files/d2a", 2)}) // a full version, without c
		v2.SourcePath = c.newRoot
		plan, dropped := planOf(t, []*Manifest{v1, v2}, 1)
		assert.Equal(t, c.want, dropped, "%s: only c leaves the backup", c.name)
		assert.Equal(t, c.want, plan.UnrecordedDrops(dropped), "%s: and no version recorded it deleted", c.name)
	}
}
