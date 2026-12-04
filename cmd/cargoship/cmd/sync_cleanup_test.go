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
