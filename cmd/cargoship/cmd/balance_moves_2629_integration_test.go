//go:build integration

package cmd

import (
	"cmp"
	"context"
	"encoding/json"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// reimbalance makes the upload at prefix and id imbalanced again, as a test
// that balances it more than once needs it to be (#2629): a balance moves
// nothing that doesn't lower the imbalance, so a second balance of an upload
// the first balanced moved nothing, where it used to move files back and
// forth for no gain. It recounts the shard statistics from the manifest's
// entries, as a balance does once it moves files (a compacted manifest
// counts only its own version's files). Then, with layout, it records each
// file layout names, by its path or the end of it after a slash, in the
// shard layout gives it; without, it records the files of the second-largest
// shard, by size, in the largest, the lower ID first of two the same size.
// It stores the manifest when that changed it. The chunks the files are in
// are left where they are: a balance reads a file from the chunk its key
// names. Not for an upload stored at a pre-#1012 key, as the manifest is
// stored at the normalized one.
func (e *uploadEmulator) reimbalance(t *testing.T, prefix, id string, layout map[string]int) {
	t.Helper()
	m := e.manifestOf(t, prefix, id)
	was, err := json.Marshal(m)
	require.NoError(t, err)
	m.RecomputeShardStats()
	if layout == nil && len(m.Shards) > 1 {
		shards := slices.Clone(m.Shards)
		slices.SortStableFunc(shards, func(a, b manifest.ShardEntry) int {
			if c := cmp.Compare(b.UncompressedSize, a.UncompressedSize); c != 0 {
				return c
			}
			return cmp.Compare(a.ID, b.ID)
		})
		if shards[1].UncompressedSize > 0 {
			layout = map[string]int{}
			for _, f := range m.Files {
				if f.ShardID == shards[1].ID {
					layout[f.Path] = shards[0].ID
				}
			}
		}
	}
	for path, shard := range layout {
		i := slices.IndexFunc(m.Files, func(f manifest.FileEntry) bool {
			return f.Path == path || strings.HasSuffix(f.Path, "/"+path)
		})
		require.GreaterOrEqual(t, i, 0, "upload %s names %s", id, path)
		m.Files[i].ShardID = shard
	}
	m.RecomputeShardStats()
	now, err := json.Marshal(m)
	require.NoError(t, err)
	if string(now) != string(was) {
		require.NoError(t, m.UploadToS3(context.Background(), e.s3, true))
	}
}

// movedFiles matches the count balance --execute prints of the files it
// moved.
var movedFiles = regexp.MustCompile(`Files moved: +(\d+)\n`)

// requireMovedFiles fails t unless out, what balance --execute printed,
// says it moved a file: a balance that moves nothing stores nothing
// (#2542, #2629), so a test of what a balance's writes do needs one that
// moves something.
func requireMovedFiles(t *testing.T, out string) {
	t.Helper()
	got := movedFiles.FindStringSubmatch(out)
	require.NotNil(t, got, "balance printed how many files it moved:\n%s", out)
	n, err := strconv.Atoi(got[1])
	require.NoError(t, err)
	require.Positive(t, n, "the balance moved files:\n%s", out)
}
