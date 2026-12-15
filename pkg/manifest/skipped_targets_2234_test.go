package manifest

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestSkippedTargets_AsTheExistingFilePolicyKeepsThem pins SkippedTargets
// (#2234): the targets --skip-existing keeps, as BatchRestore's policy
// (checkExisting) decides, so that a restore's pre-flight requests no
// retrieval of a chunk only they need. A regular file already at a file's
// path is kept. A directory there is not the file, and is UnwritableTargets'
// refusal, not kept (#2301), as is one the destination blocks, under a name
// that is a regular file. Under the other
// policies nothing is kept, and a destination that isn't there holds
// nothing.
func TestSkippedTargets_AsTheExistingFilePolicyKeepsThem(t *testing.T) {
	m := &Manifest{Version: ManifestVersion, Bucket: "b", SourcePath: "/src",
		Chunks: []ChunkEntry{{ID: 0, S3Key: "c0.tar.zst"}},
		Files: []FileEntry{
			{Path: "/src/kept.txt", Size: 1, S3Key: "c0.tar.zst"},
			{Path: "/src/dir.txt", Size: 1, S3Key: "c0.tar.zst"},
			{Path: "/src/new.txt", Size: 1, S3Key: "c0.tar.zst"},
			{Path: "/src/data/a.txt", Size: 1, S3Key: "c0.tar.zst"},
		}}
	targets := []string{"/src/kept.txt", "/src/dir.txt", "/src/new.txt", "/src/data/a.txt", "/src/none.txt"}
	dest := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dest, "kept.txt"), []byte("kept"), 0o600))
	require.NoError(t, os.Mkdir(filepath.Join(dest, "dir.txt"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(dest, "data"), nil, 0o600)) // blocks data/a.txt

	for _, tc := range []struct {
		name   string
		policy ExistingFilePolicy
		dest   string
		want   []string
	}{
		{"--skip-existing", ExistingSkip, dest, []string{"/src/kept.txt"}},
		{"the default", ExistingRefuse, dest, nil},
		{"--overwrite", ExistingOverwrite, dest, nil},
		{"a destination that isn't there", ExistingSkip, filepath.Join(dest, "not-yet"), nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			se := NewSelectiveExtractor(m, nil, 0).SetExisting(tc.policy)
			assert.Equal(t, tc.want, se.SkippedTargets(targets, tc.dest))
		})
	}
	se := NewSelectiveExtractor(m, nil, 0).SetExisting(ExistingSkip)
	refused := se.UnwritableTargets(targets, dest)
	require.Len(t, refused, 2)
	assert.Equal(t, "/src/dir.txt", refused[0].Target, "the directory is refused, not kept (#2301)")
	assert.EqualError(t, refused[0].Err, "/src/dir.txt: refusing to restore dir.txt: destination path is a directory")
	assert.Equal(t, "/src/data/a.txt", refused[1].Target, "the blocked file is refused, not kept")
	_, err := os.Stat(filepath.Join(dest, "not-yet"))
	assert.True(t, os.IsNotExist(err), "nothing is made at a destination that isn't there: %v", err)
}
