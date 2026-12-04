//go:build integration

package cmd

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestPrune_CountsOnlyObjectsThatExist pins #1454's last item: prune's
// "deleted N object(s)" counted every key a pruned version's manifest may
// have (eight name and location variants each), not the objects it removed.
// #1310 fixed the same for delete.
func TestPrune_CountsOnlyObjectsThatExist(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "prune-count"
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test a\n", "b.txt": "cargoship-test b\n"})
	require.NoError(t, e.sync(t, src, prefix))
	p := filepath.Join(src, "a.txt")
	require.NoError(t, os.WriteFile(p, []byte("cargoship-test a, edited\n"), 0o600))
	mt := time.Now().Add(5 * time.Minute)
	require.NoError(t, os.Chtimes(p, mt, mt))
	require.NoError(t, e.sync(t, src, prefix))

	vs := deletionTestVersions(t, e, prefix)
	require.Len(t, vs, 2)
	id, err := manifest.DatasetIDOf(t.Context(), vs[0], nil)
	require.NoError(t, err)

	before := len(e.keys(t, prefix))
	out, err := runOut(t, NewDatasetCmd(), "prune", "s3://"+e.bucket+"/"+prefix,
		"--dataset-id", id, "--keep-last", "1", "--force", "--region", testRegion)
	require.NoError(t, err, out)
	after := len(e.keys(t, prefix))
	// The compaction adds one backup object, which prune doesn't delete.
	removed := before + 1 - after
	require.Positive(t, removed)
	assert.Contains(t, out, fmt.Sprintf("deleted %d object(s)", removed), out)
}
