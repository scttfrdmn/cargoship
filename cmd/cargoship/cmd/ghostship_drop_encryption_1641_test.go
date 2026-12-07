package cmd

import (
	"io"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestGhostshipRun_DropEncryptionFlagNeedsASingleSource: with a config, the
// decision to drop encryption is the signed watch path's, not a flag on the
// agent host (#1641 review).
func TestGhostshipRun_DropEncryptionFlagNeedsASingleSource(t *testing.T) {
	c := newGhostshipRunCmd()
	c.SetOut(io.Discard)
	c.SetErr(io.Discard)
	c.SetArgs([]string{"--config", filepath.Join(t.TempDir(), "box.yaml"), "--drop-encryption", "--once"})
	err := c.Execute()
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrUsage)
	assert.Contains(t, err.Error(), "--drop-encryption applies only with SOURCE_DIR S3_URL")
	assert.Contains(t, err.Error(), "drop_encryption: true on each watch path")
}
