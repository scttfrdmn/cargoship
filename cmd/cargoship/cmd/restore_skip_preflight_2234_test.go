package cmd

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// skipped2234 is an upload of a.txt and b.txt in chunk c0, of c.txt in c1,
// and of d.txt in c2.
func skipped2234() (*manifest.Manifest, []string) {
	m := &manifest.Manifest{Version: manifest.ManifestVersion, Bucket: "b", SourcePath: "/src",
		Chunks: []manifest.ChunkEntry{{ID: 0, S3Key: "c0.tar.zst"}, {ID: 1, S3Key: "c1.tar.zst"},
			{ID: 2, S3Key: "c2.tar.zst"}},
		Files: []manifest.FileEntry{
			{Path: "/src/a.txt", Size: 1, ChunkID: 0, S3Key: "c0.tar.zst"},
			{Path: "/src/b.txt", Size: 1, ChunkID: 0, S3Key: "c0.tar.zst"},
			{Path: "/src/c.txt", Size: 1, ChunkID: 1, S3Key: "c1.tar.zst"},
			{Path: "/src/d.txt", Size: 1, ChunkID: 2, S3Key: "c2.tar.zst"},
		}}
	return m, []string{"/src/a.txt", "/src/b.txt", "/src/c.txt", "/src/d.txt"}
}

// TestGlacierPreflight_NoRetrievalForAFileSkipExistingKeeps pins #2234 at
// the pre-flight restore and browse take before they request a Glacier
// retrieval. With a.txt and c.txt already at the destination, --skip-existing
// keeps them and restores b.txt and d.txt, but the pre-flight never asked the
// existing-file policy, so it requested c1's retrieval, which is paid, though
// only c.txt, a file the restore keeps, needs it. It now requests only c0,
// which b.txt needs too, and c2. --overwrite still requests all three.
func TestGlacierPreflight_NoRetrievalForAFileSkipExistingKeeps(t *testing.T) {
	for _, tc := range []struct {
		name   string
		policy manifest.ExistingFilePolicy
		want   []string
	}{
		{"--skip-existing", manifest.ExistingSkip, []string{"c0.tar.zst", "c2.tar.zst"}},
		{"--overwrite", manifest.ExistingOverwrite, []string{"c0.tar.zst", "c1.tar.zst", "c2.tar.zst"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, targets := skipped2234()
			dest := t.TempDir()
			for _, name := range []string{"a.txt", "c.txt"} {
				require.NoError(t, os.WriteFile(filepath.Join(dest, name), []byte("kept"), 0o600))
			}
			for _, dryRun := range []bool{false, true} {
				se := manifest.NewSelectiveExtractor(m, nil, 0).SetExisting(tc.policy)
				plan, requested, out := preflightOf(t, &retrievalsS3{}, restoreRun{se: se, targets: targets,
					destDir: dest, dryRun: dryRun})
				assert.Equal(t, tc.want, plan.keys, "dry run %v: the chunks the files it restores need", dryRun)
				if !dryRun {
					assert.Equal(t, tc.want, requested, "the retrievals requested")
				}
				assert.Empty(t, plan.refused, "a file it keeps isn't a failure")
				assert.NotContains(t, out, "will fail")
			}
		})
	}
}

// TestGlacierPreflight_SkipExistingOfAMissingDestination pins that a
// destination that isn't there yet holds nothing to keep: every chunk is
// requested, and nothing is made there.
func TestGlacierPreflight_SkipExistingOfAMissingDestination(t *testing.T) {
	m, targets := skipped2234()
	dest := filepath.Join(t.TempDir(), "not-yet")
	se := manifest.NewSelectiveExtractor(m, nil, 0).SetExisting(manifest.ExistingSkip)
	plan, _, _ := preflightOf(t, &retrievalsS3{}, restoreRun{se: se, targets: targets, destDir: dest, dryRun: true})
	assert.Equal(t, []string{"c0.tar.zst", "c1.tar.zst", "c2.tar.zst"}, plan.keys)
	_, err := os.Stat(dest)
	assert.True(t, os.IsNotExist(err), "the pre-flight makes nothing there: %v", err)
}
