package cmd

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/manifestcache"
)

// TestViewsHoldTheEntriesTheRenameRuleCounts pins #2728's review round 6,
// finding 1, and #2747, where the views are made: a fleet writer's manifest
// cache (cacheEffective) and a prune's compaction (plannedCompaction, as
// compactVersion writes it). v1, on a source that keeps case, stores a.txt
// and records A.txt with no S3Key, and v2, on one that ignores case, stores
// b. Each view held a.txt alone, so v3 storing A.txt read as a rename of
// a.txt over it, which the chain, holding two files at the place, refused.
// Each holds A.txt with no S3Key now. Round 7: apart from its files
// (UnstoredFiles), which a reader lists, verifies and restores.
func TestViewsHoldTheEntriesTheRenameRuleCounts(t *testing.T) {
	keeps, folds := false, true
	at := func(id, prev string, f *bool, files ...manifest.FileEntry) *manifest.Manifest {
		return &manifest.Manifest{UploadID: id, PreviousManifestID: prev, DatasetID: "v1", Version: manifest.ManifestVersion,
			Prefix: "base", SourcePath: "/share/data", SourceFoldsCase: f, Files: files}
	}
	stored := func(id, name string) manifest.FileEntry {
		return manifest.FileEntry{Path: "/share/data/" + name, Size: 1, S3Key: "uploads/" + id + "/files/" + name, ObjectETag: "e", Mode: new(uint32(0o644))}
	}
	v1 := at("v1", "", &keeps, stored("v1", "a.txt"), manifest.FileEntry{Path: "/share/data/A.txt", Size: 1})
	v2 := at("v2", "v1", &folds, stored("v2", "b"))
	holdsUnstoredA := func(t *testing.T, m *manifest.Manifest) {
		t.Helper()
		i := slices.IndexFunc(m.UnstoredFiles, func(f manifest.FileEntry) bool { return f.Path == "/share/data/A.txt" })
		require.GreaterOrEqual(t, i, 0, "the view holds A.txt: %v", m.UnstoredFiles)
		assert.Empty(t, m.UnstoredFiles[i].S3Key)
		assert.False(t, slices.ContainsFunc(m.Files, func(f manifest.FileEntry) bool { return f.S3Key == "" }),
			"apart from its files: %v", m.Files)
	}

	t.Run("the manifest cache", func(t *testing.T) {
		store, err := manifestcache.NewStore(t.TempDir())
		require.NoError(t, err)
		p := cacheTestParams(t, store)
		var res syncRunResult
		cacheEffective(context.Background(), p, &res, v2, v1, nil, nil, false, nil)
		require.Empty(t, res.CacheNote)
		cached, err := store.Load(cacheKeyFor(p), 0)
		require.NoError(t, err)
		holdsUnstoredA(t, cached)
	})
	t.Run("a compaction", func(t *testing.T) {
		byID := map[string]*manifest.Manifest{"v1": v1, "v2": v2}
		fetch := func(_ context.Context, id string) (*manifest.Manifest, error) {
			if m, ok := byID[id]; ok {
				return m, nil
			}
			return nil, errors.New("no manifest " + id)
		}
		c, err := plannedCompaction(context.Background(), fetch, v2, "bkt", "base", "v1")
		require.NoError(t, err)
		holdsUnstoredA(t, c)
	})
	t.Run("the dataset a sync builds on", func(t *testing.T) {
		holdsUnstoredA(t, mergedDataset([]*manifest.Manifest{v2, v1}))
	})
}
