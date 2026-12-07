package cmd

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// forcedVersion is a version of dataset d, numbered ord, building on prev,
// recording files.
func forcedVersion(id, d string, ord int, prev string, files ...string) *manifest.Manifest {
	m := &manifest.Manifest{UploadID: id, DatasetID: d, VersionOrdinal: ord, PreviousManifestID: prev,
		SourcePath: "/src", CreatedAt: time.Date(2026, 12, 1, 0, ord, 0, 0, time.UTC)}
	for _, f := range files {
		m.Files = append(m.Files, manifest.FileEntry{Path: "/src/" + f, S3Key: id + "/" + f})
	}
	return m
}

func filePaths(m *manifest.Manifest) []string {
	var out []string
	for _, f := range m.Files {
		out = append(out, f.Path)
	}
	return out
}

// TestForcedDataset_BrokenChain pins #1639's review: when the chain of the
// HEAD a --force sync replaces can't be resolved, the guard counts against
// what the dataset's stored versions record, not against nothing, and a
// dataset that can't be told refuses the sync unless the guard is off.
func TestForcedDataset_BrokenChain(t *testing.T) {
	ctx := context.Background()
	old := forcedVersion("u0", "d", 1, "", "gone-before-the-full.txt")
	full := forcedVersion("u1", "d", 2, "", "a.txt", "b.txt")
	// u2 (ordinal 3) was deleted with --allow-dependents.
	head := forcedVersion("u3", "d", 4, "u2", "c.txt")
	other := forcedVersion("x1", "other", 1, "", "x.txt")
	later := forcedVersion("u9", "d", 5, "u3", "later.txt") // another root's HEAD, numbered after
	all := []*manifest.Manifest{other, head, old, later, full}

	t.Run("resolvable", func(t *testing.T) {
		chain := []*manifest.Manifest{forcedVersion("v1", "d", 1, "", "a.txt"), forcedVersion("v2", "d", 2, "v1", "b.txt")}
		eff, err := forcedDataset(ctx, chain[1], chain, false)
		require.NoError(t, err)
		assert.ElementsMatch(t, []string{"/src/a.txt", "/src/b.txt"}, filePaths(eff))
	})
	t.Run("broken: the stored versions back to the newest full one", func(t *testing.T) {
		eff, err := forcedDataset(ctx, head, all, false)
		require.NoError(t, err)
		require.NotNil(t, eff)
		assert.Equal(t, "u3", eff.UploadID, "the HEAD's own metadata")
		assert.ElementsMatch(t, []string{"/src/a.txt", "/src/b.txt", "/src/c.txt"}, filePaths(eff),
			"not another dataset's, not a version numbered later, not one before the full version")
	})
	t.Run("a legacy chain that can't be told", func(t *testing.T) {
		legacy := forcedVersion("l3", "", 0, "l2", "c.txt")
		_, err := forcedDataset(ctx, legacy, []*manifest.Manifest{legacy}, false)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "refusing to upload a full version in place of upload l3")
		assert.Contains(t, err.Error(), "--max-delete-percent 100")

		eff, err := forcedDataset(ctx, legacy, []*manifest.Manifest{legacy}, true)
		assert.NoError(t, err, "the guard is off")
		assert.Nil(t, eff)
	})
	t.Run("no HEAD", func(t *testing.T) {
		eff, err := forcedDataset(ctx, nil, nil, false)
		assert.NoError(t, err)
		assert.Nil(t, eff)
	})
}
