package cmd

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestSelectFilesByPath covers download --files' selection (#1250): restore
// --file's matching, an ambiguous name refusing the whole selection, unknown
// paths reported, and two paths for one file selecting it once.
func TestSelectFilesByPath(t *testing.T) {
	m := &manifest.Manifest{Files: []manifest.FileEntry{
		{Path: "/src/data/a.txt"},
		{Path: "/src/other/a.txt"},
		{Path: "/src/sub/key.pem"},
		{Path: "/src/notes/b.md"},
	}}
	se := manifest.NewSelectiveExtractor(m, nil, 0)
	paths := func(es []manifest.FileEntry) []string {
		var out []string
		for _, e := range es {
			out = append(out, e.Path)
		}
		return out
	}
	tests := []struct {
		name         string
		in           []string
		want, absent []string
		wantErr      string
	}{
		{name: "suffix and name", in: []string{"sub/key.pem", "b.md"}, want: []string{"/src/sub/key.pem", "/src/notes/b.md"}},
		{name: "recorded path", in: []string{"/src/data/a.txt"}, want: []string{"/src/data/a.txt"}},
		{name: "one file twice", in: []string{"key.pem", "/src/sub/key.pem"}, want: []string{"/src/sub/key.pem"}},
		{name: "unknown reported", in: []string{"b.md", "nope.txt"}, want: []string{"/src/notes/b.md"}, absent: []string{"nope.txt"}},
		{name: "ambiguous refused", in: []string{"b.md", "a.txt"}, wantErr: "--files a.txt: matches 2 files"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, missing, err := selectFilesByPath(se, tt.in)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				require.Nil(t, got)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.want, paths(got))
			require.Equal(t, tt.absent, missing)
		})
	}
}
