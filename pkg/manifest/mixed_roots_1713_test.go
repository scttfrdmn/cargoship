package manifest

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestMixedSourceRoots: which chains record more than one source root
// (#1713), and how the roots are named.
func TestMixedSourceRoots(t *testing.T) {
	v := func(id, root string) *Manifest { return &Manifest{UploadID: id, SourcePath: root} }
	tests := []struct {
		name  string
		chain []*Manifest
		want  []ChainRoot
	}{
		{"one version", []*Manifest{v("v1", "/a")}, nil},
		{"one root", []*Manifest{v("v3", "/a"), v("v2", "/a"), v("v1", "/a")}, nil},
		{"the same root, written differently", []*Manifest{v("v2", "/a/"), v("v1", "/a/./b/..")}, nil},
		{"a version with no root", []*Manifest{v("v2", "/a"), v("v1", "")}, nil},
		// #1735 review: a Windows root in each form, read on any OS, as
		// OutsideSourceRoot reads it.
		{"a Windows root, written differently", []*Manifest{v("v3", `C:\data\`), v("v2", `C:\data`), v("v1", "C:/data")}, nil},
		{"a relative root, written differently", []*Manifest{v("v2", "./src"), v("v1", "src")}, nil},
		{"two Windows roots", []*Manifest{v("v2", `C:\b`), v("v1", `C:\a\`)},
			[]ChainRoot{{`C:\b`, []string{"v2"}}, {`C:\a\`, []string{"v1"}}}},
		{"two roots", []*Manifest{v("v2", "/b"), v("v1", "/a")},
			[]ChainRoot{{"/b", []string{"v2"}}, {"/a", []string{"v1"}}}},
		{"a root that comes back", []*Manifest{v("v3", "/a"), v("v2", "/b"), v("v1", "/a")},
			[]ChainRoot{{"/a", []string{"v3", "v1"}}, {"/b", []string{"v2"}}}},
		{"no chain", nil, nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, MixedSourceRoots(tc.chain))
		})
	}
}
