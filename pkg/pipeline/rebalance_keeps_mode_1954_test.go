package pipeline

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"io"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestExecuteRebalancing_KeepsEachFilesHeader pins #1954: balance wrote every
// file it moved with mode 0644, whatever its source chunk recorded, and
// restore applies a chunked file's mode from its tar header. A 0600 file
// came back readable by every user, and an executable lost its execute
// bits. The new chunk now records each file's mode, owner and group as its
// source chunk did, 0000 and setuid included.
func TestExecuteRebalancing_KeepsEachFilesHeader(t *testing.T) {
	const key = "uploads/u/shard-0/chunk-0.tar"
	mtime := time.Date(2026, 12, 7, 10, 30, 15, 0, time.UTC)
	sources := []tar.Header{
		{Name: "private.txt", Mode: 0o600, Uid: 501, Gid: 20, Uname: "alice", Gname: "staff"},
		{Name: "run.sh", Mode: 0o755, Uid: 0, Gid: 0, Uname: "root", Gname: "wheel"},
		{Name: "shadow", Mode: 0o000, Uid: 0, Gid: 42, Uname: "root", Gname: "shadow"},
		{Name: "setuid", Mode: 0o4755, Uid: 0, Gid: 0, Uname: "root", Gname: "root"},
	}
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	m := &manifest.Manifest{
		Version: manifest.ManifestVersion, UploadID: "u", Bucket: "b", Prefix: "p", ShardCount: 2,
		Shards: []manifest.ShardEntry{{ID: 0}, {ID: 1}},
		Chunks: []manifest.ChunkEntry{{ID: 0, ShardID: 0, S3Key: key, FileCount: len(sources)}},
	}
	for _, h := range sources {
		body := "cargoship-test 1954 " + h.Name + "\n"
		h.Typeflag, h.Size, h.ModTime = tar.TypeReg, int64(len(body)), mtime
		require.NoError(t, tw.WriteHeader(&h))
		_, err := io.WriteString(tw, body)
		require.NoError(t, err)
		m.Chunks[0].FilePaths = append(m.Chunks[0].FilePaths, h.Name)
		m.Files = append(m.Files, manifest.FileEntry{Path: h.Name, Size: int64(len(body)), ModTime: mtime, S3Key: key, ObjectETag: "e", Mode: new(uint32(0o644))})
	}
	require.NoError(t, tw.Close())
	m.TotalFiles, m.TotalChunks = int64(len(m.Files)), 1
	store := &chunkStore{objects: map[string][]byte{"p/" + key: buf.Bytes()}, put: map[string][]byte{}}
	config := &RebalanceConfig{S3Client: store.client(t), Bucket: "b", Prefix: "p", UploadID: "u", CompressionType: "none"}

	require.NoError(t, executeRebalancing(context.Background(), m, movesOf(m), &RebalanceResult{}, config, ""))
	require.Len(t, store.put, 1, "one new chunk, for shard 1")
	for newKey, body := range store.put {
		got := map[string]*tar.Header{}
		tr := tar.NewReader(bytes.NewReader(body))
		for {
			h, err := tr.Next()
			if errors.Is(err, io.EOF) {
				break
			}
			require.NoError(t, err)
			got[h.Name] = h
		}
		for _, want := range sources {
			h := got[want.Name]
			require.NotNil(t, h, "%s holds %s", newKey, want.Name)
			assert.Equal(t, want.Mode, h.Mode, "%s keeps its mode", want.Name)
			assert.Equal(t, want.Uid, h.Uid, "%s keeps its owner", want.Name)
			assert.Equal(t, want.Gid, h.Gid, "%s keeps its group", want.Name)
			assert.Equal(t, want.Uname, h.Uname, "%s keeps its owner's name", want.Name)
			assert.Equal(t, want.Gname, h.Gname, "%s keeps its group's name", want.Name)
			assert.Equal(t, byte(tar.TypeReg), h.Typeflag, want.Name)
			assert.True(t, mtime.Equal(h.ModTime), "%s keeps its modification time", want.Name)
		}
	}
}
