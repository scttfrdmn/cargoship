//go:build integration

package cmd

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
)

// chunkFlagNotice is the start of the line a writer prints when a chunk-only
// flag packs a tree into chunks (#1461, #1647).
const chunkFlagNotice = "chunks: packing every file into chunks, not direct objects"

// chunkFlagDeferred is the part of the line sync prints when a chunk-only flag
// is set on an incremental of a direct dataset (#1798 review round 1).
const chunkFlagDeferred = "chunks, but this dataset's versions store each file as its own object"

// writeOnce runs one writer, named by writer, on src: sync, ghostship run or
// create upload, with args. It returns the prefix its uploads are under and
// what the command printed.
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
// pack a small tree into chunks in upload alone. Sync and ghostship run took
// --shard-count, --shard-strategy and --compression-level, and create upload
// took --shards, and on a tree small enough for automatic direct mode stored
// one object per file: no chunks, and no word. Setting one now packs the tree
// into chunks, and says so. (Migrate always packs, #1811.) The #1798 review's
// N4: --compression-level 0 is the default, content-aware selection, so it
// isn't one.
func TestWriters_ChunkFlagsPackIntoChunks(t *testing.T) {
	e := newUploadEmulator(t)
	src := smallTree(t) // automatic mode goes direct
	tests := []struct {
		writer  string
		flags   [][]string
		noFlags [][]string // set, but asking for nothing
	}{
		{"sync", [][]string{{"--shard-count", "4"}, {"--shard-strategy", "hash"}, {"--compression-level", "9"}},
			[][]string{nil, {"--compression-level", "0"}}},
		{"ghostship run", [][]string{{"--shard-count", "4"}, {"--shard-strategy", "hash"}, {"--compression-level", "9"}},
			[][]string{nil, {"--compression-level", "0"}}},
		{"create upload", [][]string{{"--shards", "4"}, {"--chunk-size-mb", "5"}}, [][]string{nil}},
	}
	n := 0
	name := func() string { n++; return fmt.Sprintf("chunkflags-%d", n) }
	for _, tt := range tests {
		t.Run(tt.writer, func(t *testing.T) {
			for _, args := range tt.noFlags {
				prefix, out := e.writeOnce(t, tt.writer, src, name(), args...)
				ms := e.manifestsUnder(t, prefix)
				require.Len(t, ms, 1)
				require.Zero(t, ms[0].TotalChunks, "with %v, the tree must go direct:\n%s", args, out)
				assert.NotContains(t, out, chunkFlagNotice, "%v", args)
			}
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

// versionsUnder returns the manifests under prefix in version order.
func (e *uploadEmulator) versionsUnder(t *testing.T, prefix string, want int) []*manifest.Manifest {
	t.Helper()
	ms := e.manifestsUnder(t, prefix)
	require.Len(t, ms, want)
	slices.SortFunc(ms, func(a, b *manifest.Manifest) int { return a.VersionOrdinal - b.VersionOrdinal })
	return ms
}

// TestWriters_IncrementalKeepsItsDatasetsMode pins the #1798 review's I1. A
// chunk-only flag packed an incremental of a small tree into chunks, so an
// upgraded writer whose versions were direct mixed its dataset, and prune
// refuses a mixed dataset for good. An incremental now keeps the transfer
// mode of the dataset it builds on, so the mode changes only at a full
// version, and sync says when the flag waits for one.
func TestWriters_IncrementalKeepsItsDatasetsMode(t *testing.T) {
	e := newUploadEmulator(t)
	n := 0
	name := func() string { n++; return fmt.Sprintf("keepmode-%d", n) }
	tree := func(t *testing.T) string {
		t.Helper()
		return writeSourceTree(t, map[string]string{
			"a.txt": "cargoship-test keep mode a\n", "b.txt": "cargoship-test keep mode b\n",
		})
	}
	change := func(t *testing.T, src string) {
		t.Helper()
		require.NoError(t, os.WriteFile(filepath.Join(src, "a.txt"), []byte("cargoship-test keep mode a, changed\n"), 0o600))
	}
	for _, writer := range []string{"sync", "ghostship run"} {
		t.Run(writer+": a chunk flag on a direct dataset", func(t *testing.T) {
			src, dataset := tree(t), name()
			prefix, _ := e.writeOnce(t, writer, src, dataset)
			change(t, src)
			_, out := e.writeOnce(t, writer, src, dataset, "--shard-count", "4")
			ms := e.versionsUnder(t, prefix, 2)
			require.Zero(t, ms[0].TotalChunks, "v1 must go direct")
			assert.Equal(t, manifest.SyncTypeIncremental, ms[1].SyncType)
			assert.Zero(t, ms[1].TotalChunks, "the incremental must keep its dataset's direct mode:\n%s", out)
			if writer == "sync" {
				assert.Contains(t, out, "--shard-count shapes "+chunkFlagDeferred)
				assert.Contains(t, out, "--shard-count applies from the next full version (sync --force)")
				assert.NotContains(t, out, chunkFlagNotice)

				// The flag applies from the next full version.
				_, out = e.writeOnce(t, writer, src, dataset, "--shard-count", "4", "--force")
				ms = e.versionsUnder(t, prefix, 3)
				assert.Positive(t, ms[2].TotalChunks, "a full version packs into chunks:\n%s", out)
				assert.Contains(t, out, "--shard-count shapes "+chunkFlagNotice)
			} else {
				assert.Contains(t, out, "A dataset whose versions are direct objects keeps that until its next full version")
				// The cycle's log says so for its dataset.
				assert.Contains(t, out, "--shard-count shapes "+chunkFlagDeferred)
				assert.Contains(t, out, "--shard-count applies from the next full version")
			}
		})
		t.Run(writer+": a chunked dataset with no chunk flag", func(t *testing.T) {
			src, dataset := tree(t), name()
			prefix, _ := e.writeOnce(t, writer, src, dataset, "--shard-count", "4")
			change(t, src)
			_, out := e.writeOnce(t, writer, src, dataset)
			ms := e.versionsUnder(t, prefix, 2)
			require.Positive(t, ms[0].TotalChunks, "v1 must pack into chunks")
			assert.Equal(t, manifest.SyncTypeIncremental, ms[1].SyncType)
			assert.Positive(t, ms[1].TotalChunks, "the incremental must keep its dataset's chunked mode:\n%s", out)
		})
	}
}
