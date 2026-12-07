package cmd

import (
	"bytes"
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// syncVersion returns version n of dataset u1, upload u<n>, building on prev
// ("" for a full version), which stores files, records deleted as deleted and
// records td as whether its sync tracks deletes.
func syncVersion(n int, prev string, td bool, files []string, deleted ...string) *manifest.Manifest {
	m := &manifest.Manifest{UploadID: fmt.Sprintf("u%d", n), DatasetID: "u1", VersionOrdinal: n,
		PreviousManifestID: prev, TrackDeletes: &td, DeletedPaths: deleted}
	for _, f := range files {
		m.Files = append(m.Files, manifest.FileEntry{Path: f, S3Key: fmt.Sprintf("d%d/%s", n, f), Size: 1})
	}
	return m
}

// pruneDrops runs droppedFiles on a keep-last n plan of vs, read from memory,
// and returns what it printed.
func pruneDrops(t *testing.T, vs []*manifest.Manifest, n int) (string, error) {
	t.Helper()
	byID := map[string]*manifest.Manifest{}
	for _, v := range vs {
		byID[v.UploadID] = v
	}
	fetch := func(_ context.Context, id string) (*manifest.Manifest, error) {
		if m, ok := byID[id]; ok {
			return m, nil
		}
		return nil, fmt.Errorf("no version %s", id)
	}
	plan, err := manifest.PlanKeepLast(context.Background(), vs, n, fetch)
	require.NoError(t, err)
	var out bytes.Buffer
	err = droppedFiles(context.Background(), &out, plan, fetch, false)
	return out.String(), err
}

// TestDroppedFiles_RefusesOnlyAFileNoVersionRecordedDeleted (#1757 review):
// b.txt was deleted while the syncs tracked deletes, and then they stopped.
// The kept versions record that they don't track deletes, but b.txt is out
// of the dataset because a version recorded it deleted, not because a full
// version left it out, so a prune that drops it names it and goes ahead. It
// was refused, with a message that blamed a full version. A file a full
// version left out is still refused, and the refusal names only it.
func TestDroppedFiles_RefusesOnlyAFileNoVersionRecordedDeleted(t *testing.T) {
	out, err := pruneDrops(t, []*manifest.Manifest{
		syncVersion(1, "", true, []string{"a.txt", "b.txt"}),
		syncVersion(2, "u1", true, nil, "b.txt"),
		syncVersion(3, "u2", false, []string{"c.txt"}),
		syncVersion(4, "u3", false, []string{"d.txt"}),
	}, 2)
	require.NoError(t, err, "v2 recorded b.txt deleted")
	assert.Contains(t, out, "Drop: 1 file(s)")
	assert.Contains(t, out, "b.txt")

	_, err = pruneDrops(t, []*manifest.Manifest{
		syncVersion(1, "", true, []string{"a.txt", "b.txt", "c.txt"}),
		syncVersion(2, "u1", true, nil, "b.txt"),
		syncVersion(3, "", false, []string{"a.txt"}), // a full version, without c.txt
		syncVersion(4, "u3", false, []string{"d.txt"}),
	}, 2)
	require.Error(t, err, "v3 left c.txt out")
	assert.Contains(t, err.Error(), "refusing to prune")
	assert.Contains(t, err.Error(), "1 file(s)")
	assert.Contains(t, err.Error(), "c.txt")
	assert.NotContains(t, err.Error(), "b.txt", "v2 recorded b.txt deleted")
}

// TestDroppedFiles_NamesEveryWayAFullVersionIsWritten (#1757 review): since
// #1797 a ghostship cycle whose cache entry expires uploads a full version
// only when the entry can't be re-validated, and one whose cached version was
// deleted uploads one too. The refusal named only sync --force and an expiry
// before v0.52.0.
func TestDroppedFiles_NamesEveryWayAFullVersionIsWritten(t *testing.T) {
	_, err := pruneDrops(t, []*manifest.Manifest{
		syncVersion(1, "", false, []string{"a.txt", "b.txt"}),
		syncVersion(2, "", false, []string{"a.txt"}),
	}, 1)
	require.Error(t, err)
	for _, want := range []string{
		"sync --force",
		"cached version was deleted",
		"before v0.52.0",
		"can't be re-validated",
		"a data object or a manifest it needs is gone",
		"listing the writer's uploads/ was denied",
	} {
		assert.Contains(t, err.Error(), want)
	}
}
