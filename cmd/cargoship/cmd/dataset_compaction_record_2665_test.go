package cmd

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	versionpkg "github.com/scttfrdmn/cargoship/internal/version"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestAsCompaction_RecordsTheCompaction pins the review of #2665, round 6,
// finding 1: the compaction prune stores records that it is one, so a
// balance needs no backup beside it to tell (manifest.CompactionRecord).
func TestAsCompaction_RecordsTheCompaction(t *testing.T) {
	m := &manifest.Manifest{UploadID: "v2", PreviousManifestID: "v1", SyncType: manifest.SyncTypeIncremental}
	asCompaction(m, []*manifest.Manifest{m}, time.Time{}, "b", "p", "v2", "d")
	require.NotNil(t, m.Compaction)
	assert.Equal(t, versionpkg.Version, m.Compaction.CargoshipVersion)
	assert.WithinDuration(t, time.Now(), m.Compaction.CompactedAt, time.Minute)
	assert.Empty(t, m.PreviousManifestID)
}
