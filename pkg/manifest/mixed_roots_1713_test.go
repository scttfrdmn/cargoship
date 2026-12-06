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
