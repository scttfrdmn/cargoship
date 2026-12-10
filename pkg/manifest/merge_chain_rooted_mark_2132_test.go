package manifest

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestMergeChain_ReadsTheViewRootedWhileAVersionIsHeld pins M1 of the #2139
// review of 413e2134. markMoved marks each version a read finds moved
// (readUnrooted), and the merged view took the newest version's mark
// (eff := *newest). So a moved version built on a held-rooted one was read
// unrooted, with no twins, and the older version's keys resolved under
// p/uploads/<id>/, where they aren't. The view is read unrooted only when
// every version that records its rooted prefix was found moved.
func TestMergeChain_ReadsTheViewRootedWhileAVersionIsHeld(t *testing.T) {
	version := func(id, prefix string, moved bool) *Manifest {
		return &Manifest{UploadID: id, Prefix: prefix, readUnrooted: moved}
	}
	for _, tc := range []struct {
		name  string
		chain []*Manifest
		moved bool
	}{
		{"every version moved", []*Manifest{version("v2", "/x", true), version("v1", "/x", true)}, true},
		{"an older version held", []*Manifest{version("v2", "/x", true), version("v1", "/x", false)}, false},
		{"the oldest of three held", []*Manifest{version("v3", "/x", true), version("v2", "/x", true),
			version("v1", "/x", false)}, false},
		{"an older version that records x", []*Manifest{version("v2", "/x", true), version("v1", "x", false)}, true},
		{"an older version that records /y", []*Manifest{version("v2", "/x", true), version("v1", "/y", false)}, true},
		{"the newest held", []*Manifest{version("v2", "/x", false), version("v1", "/x", true)}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.moved, MergeChain(tc.chain).readUnrooted)
		})
	}
}
