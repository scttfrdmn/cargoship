package migration

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/pipeline"
)

// TestPipelineConfig_NeverDirect pins #1811: migrate re-packs an archive into
// chunks, as its help says, but its config took automatic direct mode, so a
// small archive's files were stored as one object each, in no shard.
func TestPipelineConfig_NeverDirect(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"a.txt", "b.txt"} {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte("cargoship-test 1811 "+name), 0o600))
	}
	m := NewMigrator(&MigratorConfig{})
	cfg := m.pipelineConfig(&MigrateRequest{ShardCount: 8}, &S3Location{Bucket: "b", Key: "dataset"}, dir)
	direct, err := pipeline.PlanDirectUpload(context.Background(), cfg, dir)
	require.NoError(t, err)
	require.False(t, direct, "two small files would be stored as direct objects, not chunks")
}
