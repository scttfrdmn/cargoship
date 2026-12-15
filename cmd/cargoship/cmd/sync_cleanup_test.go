package cmd

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestSyncPipelineConfig_CleanupOnFailure pins #1563: a failed `cargoship
// sync` deletes what it stored, since it saves nothing to resume from and
// nothing else finds those objects. A ghostship cycle doesn't try: a fleet
// writer's role can't delete.
func TestSyncPipelineConfig_CleanupOnFailure(t *testing.T) {
	cfg := newSyncPipelineConfig(syncPipelineParams{bucket: "b", prefix: "p", cleanupOnFailure: true})
	assert.True(t, cfg.CleanupOnFailure, "a failed sync deletes what it stored")

	ghost := newSyncPipelineConfig(ghostshipPipelineParams(syncRunParams{bucket: "b", prefix: "p"}, nil, "", "", nil, "", 1))
	assert.False(t, ghost.CleanupOnFailure, "a fleet writer has no s3:DeleteObject to clean up with")
}

// TestSyncPipelineConfig_PartialManifest pins #2314: `cargoship sync` saves
// its partial manifest, as upload does, so `cargoship resume` of a sync a
// signal stopped skips what it stored. It saved none, so the resume found
// "no saved progress" and uploaded everything again. A ghostship cycle saves
// none: the run deletes it once the version is recorded, and a fleet
// writer's role can't delete.
func TestSyncPipelineConfig_PartialManifest(t *testing.T) {
	cfg := newSyncPipelineConfig(syncPipelineParams{bucket: "b", prefix: "p", partialManifest: true})
	assert.True(t, cfg.EnablePartialManifest, "a sync saves its partial manifest")

	ghost := newSyncPipelineConfig(ghostshipPipelineParams(syncRunParams{bucket: "b", prefix: "p"}, nil, "", "", nil, "", 1))
	assert.False(t, ghost.EnablePartialManifest, "a fleet writer has no s3:DeleteObject to remove one with")
}
