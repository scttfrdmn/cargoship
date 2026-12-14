package cmd

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// blocked2193 is an upload of data/a.txt and data/b.txt in chunk c0, and of
// ok.txt in c1.
func blocked2193() (*manifest.Manifest, []string) {
	m := &manifest.Manifest{Version: manifest.ManifestVersion, Bucket: "b", SourcePath: "/src",
		Chunks: []manifest.ChunkEntry{{ID: 0, S3Key: "c0.tar.zst"}, {ID: 1, S3Key: "c1.tar.zst"}},
		Files: []manifest.FileEntry{
			{Path: "/src/data/a.txt", Size: 1, ChunkID: 0, S3Key: "c0.tar.zst"},
			{Path: "/src/data/b.txt", Size: 1, ChunkID: 0, S3Key: "c0.tar.zst"},
			{Path: "/src/ok.txt", Size: 1, ChunkID: 1, S3Key: "c1.tar.zst"},
		}}
	return m, []string{"/src/data/a.txt", "/src/data/b.txt", "/src/ok.txt"}
}

// TestGlacierPreflight_NoRetrievalForAFileItsDestinationBlocks pins #2193 at
// the pre-flight restore and browse take before they request a Glacier
// retrieval. With data a regular file or a symlink at the destination, or
// under --overwrite a symlink or a directory at data/a.txt and data/b.txt,
// the restore fails both files, but the pre-flight passed them, with no
// refusal, and requested c0's retrieval, which is paid. It refuses them now,
// with the restore's messages, and requests only c1, which ok.txt needs.
func TestGlacierPreflight_NoRetrievalForAFileItsDestinationBlocks(t *testing.T) {
	for _, tc := range []struct {
		name      string
		overwrite bool
		setup     func(t *testing.T, dest string) error
		clause    [2]string
	}{
		{"data is a regular file", false, func(t *testing.T, dest string) error {
			return os.WriteFile(filepath.Join(dest, "data"), nil, 0o600)
		}, [2]string{"refusing to restore under data: path component is not a directory",
			"refusing to restore under data: path component is not a directory"}},
		{"data is a symlink", false, func(t *testing.T, dest string) error {
			return os.Symlink(t.TempDir(), filepath.Join(dest, "data"))
		}, [2]string{"refusing to restore under data: path component is a symlink",
			"refusing to restore under data: path component is a symlink"}},
		{"the files are symlinks, under --overwrite", true, func(t *testing.T, dest string) error {
			require.NoError(t, os.Mkdir(filepath.Join(dest, "data"), 0o700))
			if err := os.Symlink(t.TempDir(), filepath.Join(dest, "data", "a.txt")); err != nil {
				return err
			}
			return os.Symlink(t.TempDir(), filepath.Join(dest, "data", "b.txt"))
		}, [2]string{"refusing to restore data/a.txt: destination path is a symlink",
			"refusing to restore data/b.txt: destination path is a symlink"}},
		{"the files are directories, under --overwrite", true, func(t *testing.T, dest string) error {
			require.NoError(t, os.MkdirAll(filepath.Join(dest, "data", "a.txt"), 0o700))
			return os.MkdirAll(filepath.Join(dest, "data", "b.txt"), 0o700)
		}, [2]string{"refusing to restore data/a.txt: destination path is a directory",
			"refusing to restore data/b.txt: destination path is a directory"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, targets := blocked2193()
			dest := t.TempDir()
			if err := tc.setup(t, dest); err != nil {
				t.Skipf("can't make this destination here: %v", err)
			}
			policy := manifest.ExistingRefuse
			if tc.overwrite {
				policy = manifest.ExistingOverwrite
			}
			for _, dryRun := range []bool{false, true} {
				se := manifest.NewSelectiveExtractor(m, nil, 0).SetExisting(policy)
				plan, requested, out := preflightOf(t, &retrievalsS3{}, restoreRun{se: se, targets: targets,
					destDir: dest, dryRun: dryRun})
				assert.Equal(t, []string{"c1.tar.zst"}, plan.keys, "only the chunk ok.txt needs")
				if !dryRun {
					assert.Equal(t, []string{"c1.tar.zst"}, requested, "c0's retrieval isn't requested")
				}
				require.Len(t, plan.refused, 2, "%v", plan.refused)
				for i, r := range plan.refused {
					assert.Equal(t, targets[i], r.Target)
					assert.Equal(t, targets[i]+": "+tc.clause[i], r.Err.Error())
					assert.Contains(t, out, r.Err.Error(), "the restore exits without waiting, so it names them")
				}
			}
		})
	}
}
