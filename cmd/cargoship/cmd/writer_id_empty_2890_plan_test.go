package cmd

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoshipconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/launch"
)

// TestBuildRunPlan_EmptyWriterIDFlag pins #2890 review round 1 in the plan
// --config builds: it switched on flagWriterID != "", so it never learned
// --writer-id "" was given, and a config with neither writer_id nor id took
// CARGOSHIP_WRITER_ID. Given with the variable set, the flag is refused
// whatever the config names; with the variable unset, it is no writer id.
func TestBuildRunPlan_EmptyWriterIDFlag(t *testing.T) {
	cfg := func(id, writerID string) *launch.GhostShipConfig {
		return &launch.GhostShipConfig{ID: id, WriterID: writerID, S3Config: cargoshipconfig.S3Config{Bucket: "b"},
			WatchPaths: []launch.WatchPath{{Path: "/data/a"}}}
	}
	d := runDefaults{storageClass: "STANDARD", shardCount: 10, shardStrategy: "round-robin"}

	t.Setenv("CARGOSHIP_WRITER_ID", "lab-1")
	for _, c := range []*launch.GhostShipConfig{cfg("", ""), cfg("box-1", ""), cfg("box-1", "w-9")} {
		_, _, _, err := buildRunPlan(c, "", true, d)
		require.Error(t, err, "id %q, writer_id %q", c.ID, c.WriterID)
		assert.ErrorIs(t, err, ErrUsage)
		assert.Contains(t, err.Error(), `CARGOSHIP_WRITER_ID is set to "lab-1"`)
	}
	wid, _, _, err := buildRunPlan(cfg("", ""), "", false, d)
	require.NoError(t, err)
	assert.Equal(t, "lab-1", wid, "without the flag, the variable is the writer id")

	t.Setenv("CARGOSHIP_WRITER_ID", "")
	wid, sources, _, err := buildRunPlan(cfg("", ""), "", true, d)
	require.NoError(t, err)
	assert.Empty(t, wid)
	require.Len(t, sources, 1)
	assert.Empty(t, sources[0].prefix, "the single-writer layout")
}
