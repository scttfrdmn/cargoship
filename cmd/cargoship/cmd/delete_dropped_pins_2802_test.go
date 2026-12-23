package cmd

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestPlanDeleteDrops_ThePruneNamedKeepsWhatABackupPins pins #2802's
// delete part. The --keep-last a refused delete names is of the prune that
// keeps the versions a compaction's backup builds on: none when one pins
// the version deleted. The backups are read only for a refusal that names
// a prune, and when they can't be read the refusal names none, and says
// why (#2824 review round 1).
func TestPlanDeleteDrops_ThePruneNamedKeepsWhatABackupPins(t *testing.T) {
	no := new(bool)
	target := dropVersion("v1", "d1", 1, "", "", no, "a", "b")
	full := dropVersion("v2", "d1", 2, "", "v1", no, "a")
	g := &deleteGuard{finals: []*manifest.Manifest{target, full}}
	pinning := func(ids ...string) (backupPinsOf, *[][]string) {
		var asked [][]string
		return func(_ context.Context, got *deleteGuard, from []*manifest.Manifest) (map[string]backupPin, error) {
			assert.Same(t, g, got)
			var of []string
			for _, m := range from {
				of = append(of, m.UploadID)
			}
			asked = append(asked, of)
			pins := map[string]backupPin{}
			for _, id := range ids {
				pins[id] = backupPin{of: "v2"}
			}
			return pins, nil
		}, &asked
	}

	t.Run("a backup pins the version", func(t *testing.T) {
		pins, asked := pinning("v1")
		d, err := planDeleteDrops(t.Context(), target, "v1", g, "p", nil, pins)
		require.NoError(t, err)
		require.NotNil(t, d)
		assert.Equal(t, [][]string{{"v2"}}, *asked, "the backups beside the versions a prune keeps")
		assert.Zero(t, d.keepLast, "a prune keeps v1")
		err = d.refusal("s3://b/p", false)
		require.Error(t, err)
		assert.NotContains(t, err.Error(), "--keep-last")
	})
	t.Run("a backup pins another version", func(t *testing.T) {
		pins, _ := pinning("w9")
		d, err := planDeleteDrops(t.Context(), target, "v1", g, "p", nil, pins)
		require.NoError(t, err)
		assert.Equal(t, 1, d.keepLast)
	})
	// #2824 review round 1: the refusal v0.54.0 gave, with its list of
	// files, naming no prune, and why.
	t.Run("the backups can't be read", func(t *testing.T) {
		failing := func(context.Context, *deleteGuard, []*manifest.Manifest) (map[string]backupPin, error) {
			return nil, errors.New("cargoship-test 2802 denied\x1b[2J")
		}
		d, err := planDeleteDrops(t.Context(), target, "v1", g, "p", nil, failing)
		require.NoError(t, err)
		require.NotNil(t, d)
		assert.Equal(t, []string{"/src/b"}, d.files)
		assert.Zero(t, d.keepLast)
		err = d.refusal("s3://b/p", false)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "refusing to delete v1")
		assert.Contains(t, err.Error(), "/src/b")
		assert.Contains(t, err.Error(), "--allow-dropping-files to delete it anyway")
		assert.Contains(t, err.Error(), "no dataset prune is named: the backups beside the dataset's versions, "+
			"which say whether one removes this version alone, couldn't be read: cargoship-test 2802 denied")
		assert.NotContains(t, err.Error(), "\x1b", "the error is made safe for a terminal")
		assert.NotContains(t, err.Error(), "--keep-last")
		assert.NoError(t, d.refusal("s3://b/p", true), "--allow-dropping-files")
	})
	t.Run("no refusal names a prune", func(t *testing.T) {
		yes := true
		promises := dropVersion("v2", "d1", 2, "", "v1", &yes, "a") // tracks deletes: no promise
		pins, asked := pinning("v1")
		d, err := planDeleteDrops(t.Context(), target, "v1", &deleteGuard{finals: []*manifest.Manifest{target, promises}},
			"p", nil, pins)
		require.NoError(t, err)
		require.NotNil(t, d)
		assert.False(t, d.promised)
		assert.Empty(t, *asked, "no backup is read")
	})
	t.Run("--allow-dropping-files reads none", func(t *testing.T) {
		assert.Nil(t, deletePins(nil, "b", "p", true))
		assert.NotNil(t, deletePins(nil, "b", "p", false))
	})
}
