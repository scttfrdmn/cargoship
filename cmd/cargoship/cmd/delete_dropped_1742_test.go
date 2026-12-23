package cmd

import (
	"bytes"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestRemovedBy pins #1742's low from the #1988 review: an entry keeps no
// file when the delete removes its object at any key a restore reads it at,
// its own or one of its Alternates (ObjectKeys): the pre-#1012 twin, or the
// key a balance before #1637 stored the chunk at. Planned from the objects
// the delete removes, an object only at one of those keys is the one the
// version reads, and dropping the Alternates match survived as a mutant.
func TestRemovedBy(t *testing.T) {
	// Under the prefix "uploads", the resolution before #1637 named a chunk
	// balance made at the bucket root (TestChunkKeys1637_UploadRestoreVerifyDelete).
	const prefix = "uploads"
	m := &manifest.Manifest{UploadID: "v1", Prefix: prefix,
		Chunks: []manifest.ChunkEntry{{S3Key: "uploads/v1/shard-0/chunk-0.tar.zst"},
			{S3Key: "uploads/v1/shard-0/chunk-rebalance-1.tar.zst"}},
		Files: []manifest.FileEntry{{Path: "a", S3Key: "uploads/v1/shard-0/chunk-0.tar.zst"},
			{Path: "b", S3Key: "uploads/v1/shard-0/chunk-rebalance-1.tar.zst"}}}
	at := manifest.NewObjectKeys(m, prefix)
	key := at.Key(m.Files[0].S3Key)
	twin, ok := manifest.LegacySlashedKey(prefix, key)
	require.True(t, ok)
	rebalanced := at.Key(m.Files[1].S3Key)
	prior, ok := at.PriorObjectKey(rebalanced)
	require.True(t, ok, "a chunk balance made before #1637 may be at its prior key")
	require.NotEqual(t, rebalanced, prior)

	for _, c := range []struct {
		name string
		keys []string
		a, b bool // whether a's, and b's, object is removed
	}{
		{"at its key", []string{key, rebalanced}, true, true},
		{"at its pre-#1012 twin", []string{twin}, true, false},
		{"at its prior key", []string{prior}, false, true},
		{"at another object's key", []string{"uploads/uploads/v2/shard-0/chunk-0.tar.zst"}, false, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			gone := removedBy(prefix, c.keys)
			require.NotNil(t, gone)
			assert.Equal(t, c.a, gone(m, &m.Files[0]), "a")
			assert.Equal(t, c.b, gone(m, &m.Files[1]), "b")
		})
	}
	assert.Nil(t, removedBy(prefix, nil), "a delete that removes no object removes none of an entry's")
}

// TestPlanDeleteDrops_AKeptVersionWhoseChainCantBeRead pins #1742's nit from
// the #1988 review: under --allow-unreadable, a kept version whose chain runs
// through a manifest that couldn't be read holds no file a restore can read,
// so the plan names its files among the drops, the conservative side. It
// didn't say why, so the drops looked certain. The plan names the version and
// the manifest it couldn't read, in the report and in the refusal.
func TestPlanDeleteDrops_AKeptVersionWhoseChainCantBeRead(t *testing.T) {
	no := new(bool)
	target := dropVersion("v1", "d1", 1, "", "", no, "a", "b")
	g := &deleteGuard{finals: []*manifest.Manifest{target, dropVersion("v2", "d1", 2, "", "v1", no, "a"),
		dropVersion("v3", "d1", 3, "u1", "", no, "b")},
		unreadable: []unreadableManifest{{UploadID: "u1", Err: errors.New("access denied")}}}
	d, err := planDeleteDrops(t.Context(), target, "v1", g, "p", nil, nil)
	require.NoError(t, err)
	require.NotNil(t, d)
	assert.Equal(t, []string{"/src/b"}, d.files, "v3, whose chain can't be read, is counted as holding none")
	var out bytes.Buffer
	d.report(&out, false)
	assert.Contains(t, out.String(), "Upload v3, a version of the dataset, is counted as holding none of them: "+
		"its version chain runs through upload u1, whose manifest couldn't be read (--allow-unreadable).")
	err = d.refusal("s3://b/p", false)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "deleted: /src/b (a kept version whose chain runs through a manifest that couldn't be read "+
		"is counted as holding none of them: upload v3, through upload u1).")

	g.unreadable = []unreadableManifest{{UploadID: "u9", Err: errors.New("access denied")}}
	d, err = planDeleteDrops(t.Context(), target, "v1", g, "p", nil, nil)
	require.NoError(t, err)
	require.NotNil(t, d)
	out.Reset()
	d.report(&out, false)
	assert.NotContains(t, out.String(), "is counted as holding none", "v3's chain is broken elsewhere, not by a manifest it couldn't read")
	require.Error(t, d.refusal("s3://b/p", false))
	assert.NotContains(t, d.refusal("s3://b/p", false).Error(), "is counted as holding none")
}
