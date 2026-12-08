package manifest

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestSourceRelative_PlacesAsRestoreDoes pins SourceRelative (#1943): a path
// of the version relative to its root, in slash form, and whether it is
// under it; a path outside it, whole; and with no root, none is under it.
func TestSourceRelative_PlacesAsRestoreDoes(t *testing.T) {
	for _, c := range []struct {
		name, root, path, rel string
		under                 bool
	}{
		{"a UNC root in slash form, the other case", "//SRV/share", "//srv/share/d/x.txt", "d/x.txt", true},
		{"a drive root with `\\`, the other case", `C:\Data`, `c:\data\d\x.txt`, "d/x.txt", true},
		{"a POSIX root keeps its case", "/srv/Data", "/srv/data/x.txt", "/srv/data/x.txt", false},
		{"outside the root, whole", "/srv/data", "/srv/other/x.txt", "/srv/other/x.txt", false},
		// #1943 review round 2 (N1): whole, but in slash form, is still
		// outside: splitByRoot counted another root's `\` paths as its own.
		{"another drive's path with `\\`, whole, in slash form", `C:\Data`, `D:\Other\x.txt`, "D:/Other/x.txt", false},
		{"no root", "", "/srv/data/x.txt", "/srv/data/x.txt", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			m := &Manifest{SourcePath: c.root, Files: storedAt(c.path)}
			rel, under := SourceRelative(m)(c.path)
			assert.Equal(t, c.rel, rel)
			assert.Equal(t, c.under, under)
		})
	}
}
