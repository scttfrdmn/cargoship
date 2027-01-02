package cmd

import (
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoshipconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/launch"
)

// TestTagChunks_ReachesThePipeline (#1077): the opt-in reaches PipelineConfig on
// every sync-engine path: `sync --tag-chunks`, `ghostship run --tag-chunks`, and
// a signed config's tag_chunks. Off unless one of them asks.
func TestTagChunks_ReachesThePipeline(t *testing.T) {
	assert.False(t, newSyncPipelineConfig(syncPipelineParams{}).TagChunks, "sync defaults to untagged")
	assert.True(t, newSyncPipelineConfig(syncPipelineParams{tagChunks: true}).TagChunks)

	cfg, unknown, err := unmarshalGhostshipConfig([]byte(floored("writer_id: w1\ntag_chunks: true\n")))
	require.NoError(t, err)
	assert.Empty(t, unknown)
	assert.True(t, cfg.TagChunks, "tag_chunks is a config key")

	base := &launch.GhostShipConfig{WriterID: "w1", S3Config: cargoshipconfig.S3Config{Bucket: "b"},
		WatchPaths: []launch.WatchPath{{Path: "/data/a"}, {Path: "/data/b"}}}
	for _, tc := range []struct {
		name         string
		config, flag bool
		want         bool
	}{
		{"neither", false, false, false},
		{"config tag_chunks", true, false, true},
		{"--tag-chunks", false, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := *base
			c.TagChunks = tc.config
			_, sources, _, err := buildRunPlan(&c, "", false, runDefaults{tagChunks: tc.flag})
			require.NoError(t, err)
			require.Len(t, sources, 2)
			for _, s := range sources {
				assert.Equal(t, tc.want, s.tagChunks, s.sourcePath)
				pc := newSyncPipelineConfig(ghostshipPipelineParams(s, nil, "full", "", nil, "", 1))
				assert.Equal(t, tc.want, pc.TagChunks, "ghostship pipeline config for %s", s.sourcePath)
			}
		})
	}
}

// TestTagChunksFlag_OnEveryWriter: each command that writes data objects takes
// --tag-chunks, off by default.
func TestTagChunksFlag_OnEveryWriter(t *testing.T) {
	gs := NewGhostshipCmd()
	run, _, err := gs.Find([]string{"run"})
	require.NoError(t, err)
	for name, c := range map[string]*cobra.Command{
		"upload": NewUploadCmd(), "sync": NewSyncCmd(), "ghostship run": run, "balance": NewBalanceCmd(),
	} {
		fl := c.Flags().Lookup("tag-chunks")
		if assert.NotNil(t, fl, "%s must take --tag-chunks", name) {
			assert.Equal(t, "false", fl.DefValue, "%s --tag-chunks must default to off", name)
		}
	}
}
