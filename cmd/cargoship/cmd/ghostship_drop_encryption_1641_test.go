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

// TestForceSyncCommand: the command a refusal names writes the next version
// of the same source as the same writer, quoted for a shell.
func TestForceSyncCommand(t *testing.T) {
	tests := []struct {
		name string
		p    syncRunParams
		want string
	}{
		{name: "a --config-url writer, at the bucket root",
			p:    syncRunParams{bucket: "b", prefix: "writers/w1", writerID: "w1", sourcePath: "/data"},
			want: "cargoship sync --force --writer-id w1 /data s3://b/"},
		{name: "a writer under a base",
			p:    syncRunParams{bucket: "b", prefix: "fleet/base/writers/w1", writerID: "w1", sourcePath: "/data"},
			want: "cargoship sync --force --writer-id w1 /data s3://b/fleet/base"},
		{name: "a path a shell splits",
			p:    syncRunParams{bucket: "b", prefix: "writers/w1", writerID: "w1", sourcePath: "/Volumes/My Share/it's"},
			want: `cargoship sync --force --writer-id w1 '/Volumes/My Share/it'\''s' s3://b/`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, forceSyncCommand(tt.p))
		})
	}
	assert.Equal(t, "''", shellWord(""))
}
