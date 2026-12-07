//go:build integration

package cmd

import (
	"bytes"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/pipeline"
)

// chunkFlagNotice is the start of the line a writer prints when a chunk-only
// flag packs a tree into chunks (#1461, #1647).
const chunkFlagNotice = "chunks: packing every file into chunks, not direct objects"

// writeOnce runs one writer, named by writer, on src: sync, ghostship run,
// migrate or create upload, with args. It returns the prefix its one upload
// is under and what the command printed.
func (e *uploadEmulator) writeOnce(t *testing.T, writer, src, name string, args ...string) (prefix, out string) {
	t.Helper()
	var buf bytes.Buffer
	run := func(c interface {
		SetArgs([]string)
		Execute() error
	}, argv []string) {
		t.Helper()
		c.SetArgs(argv)
		err := c.Execute()
		require.NoError(t, err, "%s %v:\n%s", writer, args, buf.String())
	}
	switch writer {
	case "sync":
		c := NewSyncCmd()
		c.SetOut(&buf)
		c.SetErr(&buf)
		c.SilenceUsage = true
		run(c, append([]string{src, "s3://" + e.bucket + "/" + name, "--region", testRegion, "--ignore-budget"}, args...))
		return name, buf.String()
	case "ghostship run":
		c := NewGhostshipCmd()
		c.SetOut(&buf)
		c.SetErr(&buf)
		c.SilenceUsage = true
		run(c, append([]string{"run", src, "s3://" + e.bucket + "/" + name, "--writer-id", "w1", "--once",
			"--ignore-budget", "--region", testRegion, "--manifest-cache-dir", t.TempDir()}, args...))
		return pipeline.WriterPrefix(name, "w1"), buf.String()
	case "migrate":
		key := name + "-source.tar.gz"
		putLegacyArchive(t, e, key, migrateSource(name))
		c := NewMigrateCmd()
		c.SetOut(&buf)
		c.SetErr(&buf)
		c.SilenceUsage = true
		run(c, append([]string{"s3://" + e.bucket + "/" + key, "s3://" + e.bucket + "/" + name,
			"--region", testRegion, "--ignore-budget", "--temp-dir", t.TempDir()}, args...))
		return name, buf.String()
	case "create upload":
		c := NewCreatePipelineCmd()
		c.SetOut(&buf)
		c.SetErr(&buf)
		c.SilenceUsage = true
		run(c, append([]string{src, "--prefix", name, "--bucket", e.bucket, "--region", testRegion,
			"--progress-format", "text", "--workers", "2"}, args...))
		return name, buf.String()
	}
	t.Fatalf("no writer %q", writer)
	return "", ""
}

// TestWriters_ChunkFlagsPackIntoChunks pins #1647: #1461 made a chunk-only flag
// pack a small tree into chunks in upload alone. Sync, ghostship run and
// migrate took --shard-count, --shard-strategy and --compression-level, and
// create upload took --shards, and on a tree small enough for automatic
// direct mode stored one object per file: no chunks, and no word. Setting
// one now packs the tree into chunks, and says so.
func TestWriters_ChunkFlagsPackIntoChunks(t *testing.T) {
	e := newUploadEmulator(t)
	src := smallTree(t) // automatic mode goes direct
	tests := []struct {
		writer string
		flags  [][]string
	}{
		{"sync", [][]string{{"--shard-count", "4"}, {"--shard-strategy", "hash"}, {"--compression-level", "9"}}},
		{"ghostship run", [][]string{{"--shard-count", "4"}, {"--shard-strategy", "hash"}, {"--compression-level", "9"}}},
		{"migrate", [][]string{{"--shard-count", "4"}, {"--compression-level", "9"}}},
		{"create upload", [][]string{{"--shards", "4"}, {"--chunk-size-mb", "5"}}},
	}
	n := 0
	name := func() string { n++; return fmt.Sprintf("chunkflags-%d", n) }
	for _, tt := range tests {
		t.Run(tt.writer, func(t *testing.T) {
			prefix, out := e.writeOnce(t, tt.writer, src, name())
			ms := e.manifestsUnder(t, prefix)
			require.Len(t, ms, 1)
			require.Zero(t, ms[0].TotalChunks, "with no chunk-only flag, the tree must go direct:\n%s", out)
			assert.NotContains(t, out, chunkFlagNotice)

			for _, args := range tt.flags {
				prefix, out := e.writeOnce(t, tt.writer, src, name(), args...)
				ms := e.manifestsUnder(t, prefix)
				require.Len(t, ms, 1)
				assert.Positive(t, ms[0].TotalChunks, "%s %v must pack the tree into chunks:\n%s", tt.writer, args, out)
				assert.Contains(t, out, args[0]+" shapes "+chunkFlagNotice, "%s %v must say so", tt.writer, args)
			}
		})
	}
}
