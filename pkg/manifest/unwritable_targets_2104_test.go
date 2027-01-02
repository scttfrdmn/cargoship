package manifest

import (
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestUnwritableTargets pins #2104's question of a restore: which of its
// targets, resolved as BatchRestore resolves them, a file name or a path
// suffix included, it fails before fetching anything for them, each with the
// refusal BatchRestore fails it with (#2072). Only Windows refuses these
// names; a target that names no file is BatchRestore's to report.
func TestUnwritableTargets(t *testing.T) {
	m := &Manifest{Version: ManifestVersion, SourcePath: "/src", Files: []FileEntry{
		{Path: "/src/ok.txt", S3Key: "c1", ObjectETag: "e", Mode: new(uint32(0o644))}, {Path: "/src/CON", S3Key: "c0", ObjectETag: "e", Mode: new(uint32(0o644))}, {Path: "/src/d /f.txt", S3Key: "c1", ObjectETag: "e", Mode: new(uint32(0o644))},
		{Path: `/src/a\b.txt`, S3Key: "c2", ObjectETag: "e", Mode: new(uint32(0o644))}, {Path: "/src/x?y.txt", S3Key: "c2", ObjectETag: "e", Mode: new(uint32(0o644))},
	}}
	dest := t.TempDir()
	for _, flatten := range []bool{false, true} {
		se := NewSelectiveExtractor(m, nil, 0).SetFlatten(flatten)
		got := se.UnwritableTargets([]string{"/src/ok.txt", "CON", "d /f.txt", `/src/a\b.txt`, "/src/x?y.txt",
			"/src/missing.txt"}, dest)
		if runtime.GOOS != "windows" {
			assert.Empty(t, got, "only Windows refuses these names")
			continue
		}
		want := map[string]string{"CON": "/src/CON", `/src/a\b.txt`: `/src/a\b.txt`, "/src/x?y.txt": "/src/x?y.txt"}
		if !flatten {
			want["d /f.txt"] = "/src/d /f.txt" // --flatten leaves the directory out
		}
		require.Len(t, got, len(want), "%v", got)
		for _, r := range got {
			path, ok := want[r.Target]
			require.True(t, ok, "%q isn't refused", r.Target)
			assert.Equal(t, path, r.Path, "the path the manifest records")
			_, err := se.restorePath(dest, path)
			require.Error(t, err)
			assert.Equal(t, err.Error(), r.Err.Error(), "the refusal BatchRestore gives %s", path)
		}
	}
}
