//go:build integration

package cmd

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestUpload_ChunkFlagsPackIntoChunks pins #1461: a small tree went direct
// automatically, and direct mode makes no chunks, so --compression-level,
// --shard-count, --shard-strategy, --enable-dedup and --frame-size were taken
// and dropped without a word. Setting one now packs the tree into chunks.
func TestUpload_ChunkFlagsPackIntoChunks(t *testing.T) {
	e := newUploadEmulator(t)
	src := smallTree(t) // automatic mode would go direct
	tests := []struct {
		name       string
		args       []string
		wantDirect bool
	}{
		{"--compression-level", []string{"--compression-level", "9"}, false},
		{"--shard-count", []string{"--shard-count", "4"}, false},
		{"--shard-strategy", []string{"--shard-strategy", "hash"}, false},
		{"--enable-dedup", []string{"--enable-dedup"}, false},
		{"--frame-size", []string{"--frame-size", "8MiB"}, false},
		{"--enable-dedup=false asks for nothing", []string{"--enable-dedup=false"}, true},
		// #1798 review round 1 (N4): 0 is the default, content-aware selection.
		{"--compression-level 0 asks for nothing", []string{"--compression-level", "0"}, true},
	}
	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			prefix := "chunkflag-" + string(rune('a'+i))
			assert.Equal(t, tt.wantDirect, e.uploadMode(t, src, prefix, tt.args...), "%v", tt.args)
		})
	}
}

// TestUpload_ChunkFlagsWithForcedDirectMode: forcing direct mode and setting a
// flag that shapes chunks contradict each other, so it's a usage error (#1461),
// and nothing is uploaded.
func TestUpload_ChunkFlagsWithForcedDirectMode(t *testing.T) {
	e := newUploadEmulator(t)
	src := smallTree(t)
	tests := []struct {
		args []string
		want string
	}{
		{[]string{"--direct-upload", "--compression-level", "9"}, "--compression-level shapes chunks"},
		{[]string{"--force-direct-upload", "--shard-count", "4", "--enable-dedup"}, "--shard-count, --enable-dedup shape chunks"},
	}
	for _, tt := range tests {
		t.Run(strings.Join(tt.args, " "), func(t *testing.T) {
			_, err := e.upload(t, src, "forced", tt.args...)
			require.Error(t, err)
			assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
			assert.Contains(t, err.Error(), tt.want)
		})
	}
	assert.Empty(t, e.keys(t, "forced"))
}

// TestUpload_CompressionLevelZeroWithForcedDirectMode pins the #1798
// review's N4: --compression-level 0 is the default, content-aware
// selection, so it shapes nothing and doesn't contradict --direct-upload. It
// was a usage error with it, and packed a small tree into chunks without it.
func TestUpload_CompressionLevelZeroWithForcedDirectMode(t *testing.T) {
	e := newUploadEmulator(t)
	src := smallTree(t)
	assert.True(t, e.uploadMode(t, src, "level0", "--direct-upload", "--compression-level", "0"),
		"--direct-upload stores each file as its own object")
}

// TestUpload_ResumeDirectWithChunkFlags: a direct-mode upload resumes direct
// (#1282), so a chunk-shaping flag on its resume would be dropped; it's a usage
// error instead (#1461).
func TestUpload_ResumeDirectWithChunkFlags(t *testing.T) {
	e := newUploadEmulator(t)
	src := smallTree(t)
	e.saveInterruptedState(t, src, "resume-chunkflag", "20261203-resumecf", resume.TransferModeDirect)
	_, err := e.upload(t, src, "resume-chunkflag", "--resume", "--compression-level", "9")
	require.Error(t, err)
	assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
	assert.Contains(t, err.Error(), "--compression-level shapes chunks")
	assert.Empty(t, e.keys(t, "resume-chunkflag"))
}
