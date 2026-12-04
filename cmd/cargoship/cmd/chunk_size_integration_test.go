//go:build integration

package cmd

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestCreateUpload_ChunkSizeMB pins #1492 against the emulator: create upload
// --chunk-size-mb was accepted and ignored, so chunks were sized adaptively
// whatever it said. Six 6 MiB files are one adaptive chunk; with a 12 MiB
// size they are three chunks of two files each.
func TestCreateUpload_ChunkSizeMB(t *testing.T) {
	e := newUploadEmulator(t)
	useBudgetStore(t)
	src := t.TempDir()
	for i := 0; i < 6; i++ {
		body := []byte(strings.Repeat(fmt.Sprintf("cargoship-test 1492 file %d ", i), (6<<20)/26+1)[:6<<20])
		require.NoError(t, os.WriteFile(filepath.Join(src, fmt.Sprintf("f%d.dat", i)), body, 0o600))
	}

	for _, tc := range []struct {
		name       string
		args       []string
		wantChunks int
	}{
		{"adaptive by default", nil, 1},
		{"--chunk-size-mb 12", []string{"--chunk-size-mb", "12"}, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prefix := fmt.Sprintf("chunk-1492-%d", time.Now().UnixNano())
			out, err := e.createUpload(t, append([]string{src, "--prefix", prefix}, tc.args...)...)
			require.NoError(t, err, out)
			ms := e.manifestsUnder(t, prefix)
			require.Len(t, ms, 1)
			m := ms[0]
			require.Len(t, m.Files, 6)
			assert.Equal(t, tc.wantChunks, m.TotalChunks, "chunks: %+v", m.Chunks)
			perChunk := map[int]int{}
			for _, f := range m.Files {
				perChunk[f.ChunkID]++
			}
			assert.Len(t, perChunk, tc.wantChunks)
		})
	}
}

// TestCreateUpload_ChunkSizeMBPacksASmallTree: a small tree goes direct, one
// object per file, which makes no chunks for --chunk-size-mb to size. A set
// size packs it into chunks instead of being dropped (#1492).
func TestCreateUpload_ChunkSizeMBPacksASmallTree(t *testing.T) {
	e := newUploadEmulator(t)
	useBudgetStore(t)
	src := smallTree(t)
	for _, tc := range []struct {
		name       string
		args       []string
		wantDirect bool
	}{
		{"default goes direct", nil, true},
		{"--chunk-size-mb packs into chunks", []string{"--chunk-size-mb", "5"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prefix := fmt.Sprintf("chunk-small-1492-%d", time.Now().UnixNano())
			out, err := e.createUpload(t, append([]string{src, "--prefix", prefix}, tc.args...)...)
			require.NoError(t, err, out)
			ms := e.manifestsUnder(t, prefix)
			require.Len(t, ms, 1)
			assert.Equal(t, tc.wantDirect, ms[0].TotalChunks == 0, "chunks: %d", ms[0].TotalChunks)
		})
	}
}
