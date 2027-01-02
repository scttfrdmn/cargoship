package pipeline

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// chunkStore is an S3 bucket "b" for a rebalance: it answers a GET or HEAD
// of each of objects (key → body), 404 for any other key, and stores each
// PUT.
type chunkStore struct {
	mu      sync.Mutex
	objects map[string][]byte
	put     map[string][]byte
}

// client returns an S3 client of s, on a server t closes.
func (s *chunkStore) client(t *testing.T) *s3.Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := strings.TrimPrefix(r.URL.Path, "/b/")
		s.mu.Lock()
		defer s.mu.Unlock()
		if r.Method == http.MethodPut {
			body, err := io.ReadAll(r.Body)
			if err != nil {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			s.put[key] = body
			w.WriteHeader(http.StatusOK)
			return
		}
		body, ok := s.objects[key]
		if !ok {
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusNotFound)
			if r.Method != http.MethodHead {
				_, _ = io.WriteString(w, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>NoSuchKey</Code><Message>The specified key does not exist.</Message></Error>`)
			}
			return
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		w.WriteHeader(http.StatusOK)
		if r.Method != http.MethodHead {
			_, _ = w.Write(body)
		}
	}))
	t.Cleanup(srv.Close)
	return s3.New(s3.Options{
		Region: "us-east-1", BaseEndpoint: aws.String(srv.URL), UsePathStyle: true, RetryMaxAttempts: 1,
		Credentials:                credentials.NewStaticCredentialsProvider("test", "test", ""),
		RequestChecksumCalculation: aws.RequestChecksumCalculationWhenRequired,
	})
}

// tarOf returns an uncompressed tar of files (name → body).
func tarOf(t *testing.T, files map[string]string) []byte {
	t.Helper()
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	sort.Strings(names)
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, name := range names {
		require.NoError(t, tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(files[name])),
			Typeflag: tar.TypeReg}))
		_, err := io.WriteString(tw, files[name])
		require.NoError(t, err)
	}
	require.NoError(t, tw.Close())
	return buf.Bytes()
}

// untar returns the members of the tar data (name → body).
func untar(t *testing.T, data []byte) map[string]string {
	t.Helper()
	out := map[string]string{}
	tr := tar.NewReader(bytes.NewReader(data))
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return out
		}
		require.NoError(t, err)
		body, err := io.ReadAll(tr)
		require.NoError(t, err)
		out[h.Name] = string(body)
	}
}

// compactedPair is the manifest of a version v2 that dataset prune compacted
// over v1, under the prefix "p": v1's chunk 0 of shard 0 holds a.txt as v1
// stored it and c.txt, v2's holds a.txt as v2 stored it, of the same size,
// and the compaction names a.txt in v2's chunk and c.txt in v1's (#1451).
// v1's chunk comes first. It returns the manifest, the store holding both
// chunks, and the bodies the manifest names.
func compactedPair(t *testing.T) (*manifest.Manifest, *chunkStore, map[string]string) {
	t.Helper()
	const v1Key, v2Key = "uploads/v1/shard-0/chunk-0.tar", "uploads/v2/shard-0/chunk-0.tar"
	want := map[string]string{"a.txt": "cargoship-test 1930 a as v2 stored it\n", "c.txt": "cargoship-test 1930 c\n"}
	store := &chunkStore{
		objects: map[string][]byte{
			"p/" + v1Key: tarOf(t, map[string]string{"a.txt": "cargoship-test 1930 a as v1 stored it\n", "c.txt": want["c.txt"]}),
			"p/" + v2Key: tarOf(t, map[string]string{"a.txt": want["a.txt"]}),
		},
		put: map[string][]byte{},
	}
	sum := func(s string) string { h := sha256.Sum256([]byte(s)); return hex.EncodeToString(h[:]) }
	file := func(path, key string) manifest.FileEntry {
		return manifest.FileEntry{Path: path, Size: int64(len(want[path])), S3Key: key, Checksum: sum(want[path]), ObjectETag: "e", Mode: new(uint32(0o644))}
	}
	m := &manifest.Manifest{
		Version: manifest.ManifestVersion, UploadID: "v2", Bucket: "b", Prefix: "p", ShardCount: 2,
		ChecksumAlgorithm: manifest.ChecksumAlgorithmSHA256,
		Shards:            []manifest.ShardEntry{{ID: 0}, {ID: 1}},
		Chunks: []manifest.ChunkEntry{
			{ID: 0, ShardID: 0, S3Key: v1Key, FileCount: 2, FilePaths: []string{"a.txt", "c.txt"}},
			{ID: 0, ShardID: 0, S3Key: v2Key, FileCount: 1, FilePaths: []string{"a.txt"}},
		},
		Files:       []manifest.FileEntry{file("a.txt", v2Key), file("c.txt", v1Key)},
		TotalChunks: 2, TotalFiles: 2,
	}
	return m, store, want
}

// movesOf moves every file of m to shard 1.
func movesOf(m *manifest.Manifest) *RebalancePlan {
	plan := &RebalancePlan{}
	for _, f := range m.Files {
		plan.Moves = append(plan.Moves, FileMove{File: f, SourceShard: f.ShardID, TargetShard: 1, SourceChunk: f.ChunkID,
			TargetChunk: -1})
	}
	return plan
}

// TestExecuteRebalancing_ReadsEachFileFromTheChunkItsKeyNames pins #1930: a
// compacted manifest holds two chunks 0 of shard 0, and balance read every
// file it moved from one chunk by that ID, the first: a.txt as v1 stored it,
// with the size of v2's, written to the new chunk as v2's a.txt, and v2's
// own chunk left in the manifest, named by nothing.
func TestExecuteRebalancing_ReadsEachFileFromTheChunkItsKeyNames(t *testing.T) {
	m, store, want := compactedPair(t)
	plan := movesOf(m)
	config := &RebalanceConfig{S3Client: store.client(t), Bucket: "b", Prefix: "p", UploadID: "v2", CompressionType: "none"}
	result := &RebalanceResult{}

	require.NoError(t, executeRebalancing(context.Background(), m, plan, result, config, ""))
	require.Len(t, store.put, 1, "one new chunk, for shard 1")
	for key, body := range store.put {
		assert.Equal(t, want, untar(t, body), "the new chunk %s holds each file as the manifest names it", key)
	}
	require.Len(t, m.Chunks, 1, "the new chunk alone: both source chunks are vacated")
	assert.ElementsMatch(t, []string{"p/uploads/v1/shard-0/chunk-0.tar", "p/uploads/v2/shard-0/chunk-0.tar"},
		result.ObsoleteChunkKeys)
}

// TestExecuteRebalancing_RefusesAFileThatDoesntMatchItsChecksum pins the
// check #1930 adds: balance writes a file it moves only with the bytes its
// recorded checksum vouches for, as restore restores one (#270), so no
// misread chunk becomes the stored copy of a file. It is refused before
// anything is written. #3169: the refusal states the mismatch and a way on,
// and names no cause: under the format floor no balance before v0.52.0
// wrote the version, and no repair exists.
func TestExecuteRebalancing_RefusesAFileThatDoesntMatchItsChecksum(t *testing.T) {
	m, store, _ := compactedPair(t)
	store.objects["p/uploads/v2/shard-0/chunk-0.tar"] = tarOf(t, map[string]string{"a.txt": "cargoship-test 1930 a as v9 stored it\n"})
	config := &RebalanceConfig{S3Client: store.client(t), Bucket: "b", Prefix: "p", UploadID: "v2", CompressionType: "none"}

	err := executeRebalancing(context.Background(), m, movesOf(m), &RebalanceResult{}, config, "")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "a.txt")
	assert.Contains(t, err.Error(), "p/uploads/v2/shard-0/chunk-0.tar")
	assert.Contains(t, err.Error(), "checksum")
	assert.Contains(t, err.Error(), "run `verify --deep` on the version", "the refusal names a next step")
	assert.Contains(t, err.Error(), "doesn't match the SHA-256 checksum its manifest records")
	assert.Contains(t, err.Error(), "which may hold the good copy, until you know why")
	assert.Contains(t, err.Error(), "restore the file from a version `verify --deep` passes, or upload it again "+
		"from its source")
	for _, stale := range []string{"repaired", "v0.31.0", "v0.51.1", "issues/1930", "issues/1940"} {
		assert.NotContains(t, err.Error(), stale)
	}
	assert.Empty(t, store.put, "nothing is written")
}

// TestInspectSourceChunks_ACompactedManifestsChunksByKey pins #1930 for the
// check before a balance writes: it HEADs the chunks the moves read from to
// learn their class, size and whether they are vacated. By ID, it HEADed
// one chunk for the two, the first, and said it was vacated, and the plan
// counted one chunk affected.
func TestInspectSourceChunks_ACompactedManifestsChunksByKey(t *testing.T) {
	m, store, _ := compactedPair(t)
	plan := movesOf(m)

	sources, err := InspectSourceChunks(context.Background(), store.client(t), "b", m, plan)
	require.NoError(t, err)
	var keys []string
	for _, s := range sources {
		keys = append(keys, s.Key)
		assert.True(t, s.Vacated, "%s: every file it holds moves", s.Key)
	}
	assert.Equal(t, []string{"p/uploads/v1/shard-0/chunk-0.tar", "p/uploads/v2/shard-0/chunk-0.tar"}, keys)
}

// TestCreateRebalancePlan_CountsACompactedManifestsChunksByKey: the plan of a
// balance that moves a file from each of two chunks 0 of a compacted
// manifest affects two chunks. It counted one, by ID.
//
// #2659: a balance moves only the version's own files, so c.txt, in v1's
// chunk, stays, and the two are v2's own chunks 0 of shards 0 and 1, whose
// IDs are alike as those of two versions are: an upload numbers its chunks
// from 0 in each shard (#455). a.txt and e.txt move, one from each: d.txt
// and g.txt, in chunks 1 of those shards, and h.txt, in shard 2, shape the
// shards so that no other file does.
func TestCreateRebalancePlan_CountsACompactedManifestsChunksByKey(t *testing.T) {
	m, _, _ := compactedPair(t)
	m.Files = append(m.Files,
		manifest.FileEntry{Path: "d.txt", Size: 40, ShardID: 0, ChunkID: 1, S3Key: "uploads/v2/shard-0/chunk-1.tar"},
		manifest.FileEntry{Path: "e.txt", Size: 37, ShardID: 1, S3Key: "uploads/v2/shard-1/chunk-0.tar"},
		manifest.FileEntry{Path: "g.txt", Size: 44, ShardID: 1, ChunkID: 1, S3Key: "uploads/v2/shard-1/chunk-1.tar"},
		manifest.FileEntry{Path: "h.txt", Size: 35, ShardID: 2, S3Key: "uploads/v2/shard-2/chunk-0.tar"})
	m.ShardCount = 4
	m.Shards = []manifest.ShardEntry{{ID: 0}, {ID: 1}, {ID: 2}, {ID: 3}}
	for _, f := range m.Files {
		m.Shards[f.ShardID].UncompressedSize += f.Size
		m.Shards[f.ShardID].FileCount++
	}
	balance, err := AnalyzeShardBalance(m, 1.0)
	require.NoError(t, err)
	plan, err := createRebalancePlan(m, balance, 1.0)
	require.NoError(t, err)
	require.Len(t, plan.Moves, 2, "both files move: %+v", plan.Moves)
	assert.Equal(t, 2, plan.ChunksAffected, "v2's chunks 0 of shards 0 and 1")
}
