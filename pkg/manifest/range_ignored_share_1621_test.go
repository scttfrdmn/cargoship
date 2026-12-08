package manifest

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// framedChunks builds one manifest of n framed .tar.zst chunks, each of
// perChunk small files cut into frames of frameSize uncompressed bytes, and
// returns it, each chunk's bytes by key, and every file's path.
func framedChunks(t *testing.T, n, perChunk int, frameSize int64) (*Manifest, map[string][]byte, []string) {
	t.Helper()
	var m *Manifest
	objects := map[string][]byte{}
	var targets []string
	for c := 0; c < n; c++ {
		files := make([]framedFile, perChunk)
		for i := range files {
			files[i] = framedFile{
				name:    fmt.Sprintf("c%02d/f-%03d.txt", c, i),
				content: bytes.Repeat([]byte(fmt.Sprintf("cargoship-1621 chunk %02d file %03d|", c, i)), 30),
			}
			targets = append(targets, files[i].name)
		}
		key := fmt.Sprintf("backups/uploads/20260909-frame/shard-0/chunk-%d.tar.zst", c)
		obj, frames, offsets := buildStdlibFramedChunk(t, files, frameSize)
		objects[key] = obj
		one := framedManifest(key, files, frames, offsets)
		one.Chunks[0].ID = c
		one.Chunks[0].CompressedSize = int64(len(obj))
		for i := range one.Files {
			one.Files[i].ChunkID = c
			one.Files[i].Checksum = sha256hexIndep(files[i].content)
		}
		if m == nil {
			m = one
			continue
		}
		m.Chunks = append(m.Chunks, one.Chunks[0])
		m.Files = append(m.Files, one.Files...)
	}
	m.ChecksumAlgorithm = ChecksumAlgorithmSHA256
	m.TotalFiles, m.TotalChunks = int64(len(m.Files)), len(m.Chunks)
	return m, objects, targets
}

// rangeStore serves objects by key. It honors Range as S3 does, or, as some
// S3-compatible endpoints do, ignores it and returns the whole object. It
// counts the GETs and the bytes it served. Safe for concurrent use.
type rangeStore struct {
	objects map[string][]byte
	honor   bool
	// fail, when set, is asked before each GET and fails it when it says so.
	fail func(key string, n int) error

	mu     sync.Mutex
	gets   map[string]int
	served int64
}

func newRangeStore(objects map[string][]byte, honor bool) *rangeStore {
	return &rangeStore{objects: objects, honor: honor, gets: map[string]int{}}
}

func (s *rangeStore) GetObject(_ context.Context, in *s3.GetObjectInput, _ ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	key := aws.ToString(in.Key)
	obj, ok := s.objects[key]
	if !ok {
		return nil, fmt.Errorf("cargoship-test: no object %q", key)
	}
	s.mu.Lock()
	s.gets[key]++
	n := s.gets[key]
	s.mu.Unlock()
	if s.fail != nil {
		if err := s.fail(key, n); err != nil {
			return nil, err
		}
	}
	body := obj
	var cr *string
	if s.honor && in.Range != nil {
		var start, end int64
		if _, err := fmt.Sscanf(*in.Range, "bytes=%d-%d", &start, &end); err != nil {
			return nil, err
		}
		if start < 0 || end >= int64(len(obj)) || start > end {
			return nil, fmt.Errorf("range %q out of bounds", *in.Range)
		}
		body = obj[start : end+1]
		v := fmt.Sprintf("bytes %d-%d/%d", start, end, len(obj))
		cr = &v
	}
	s.mu.Lock()
	s.served += int64(len(body))
	s.mu.Unlock()
	return &s3.GetObjectOutput{Body: io.NopCloser(bytes.NewReader(body)), ContentRange: cr,
		ContentLength: aws.Int64(int64(len(body)))}, nil
}

// totalGets is every GET the store answered or failed.
func (s *rangeStore) totalGets() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	var n int64
	for _, g := range s.gets {
		n += int64(g)
	}
	return n
}

// framesHoldingFiles is how many frames hold one of m's files, and their
// compressed bytes.
func framesHoldingFiles(m *Manifest) (frames, size int64) {
	seen := map[frameKey]bool{}
	for _, f := range m.Files {
		for i := range m.Chunks {
			c := &m.Chunks[i]
			if c.S3Key != f.S3Key {
				continue
			}
			fr := findFrame(c.Frames, f.ArchiveOffset, f.Size)
			if k := (frameKey{c.S3Key, fr.CompressedOffset}); fr != nil && !seen[k] {
				seen[k] = true
				frames++
				size += fr.CompressedSize
			}
		}
	}
	return frames, size
}

// TestBatchRestore_ARangeIgnoringEndpointSendsEachChunkOnce pins #1621's item
// 3. Each frame group sends a ranged GET of its frame. An endpoint that
// ignores Range answers each with the whole chunk, and nothing kept it for
// the chunk's other frames, so a chunk was downloaded once for every frame
// that held a requested file: egress and time that grew with the chunk's
// frame count, 16 MiB a frame by default. The chunk an answer returned whole
// now serves the chunk's other frames, each still checked against its own
// checksum (#1429), so each chunk is sent once. An endpoint that honors Range
// is sent each frame once, as before.
func TestBatchRestore_ARangeIgnoringEndpointSendsEachChunkOnce(t *testing.T) {
	m, objects, targets := framedChunks(t, 4, 50, 6<<10)
	frames, frameBytes := framesHoldingFiles(m)
	var whole int64
	for _, o := range objects {
		whole += int64(len(o))
	}
	require.GreaterOrEqual(t, frames, int64(4*len(objects)), "each chunk must have several frames")

	for _, honor := range []bool{true, false} {
		t.Run(fmt.Sprintf("honors Range %v", honor), func(t *testing.T) {
			store := newRangeStore(objects, honor)
			dest := t.TempDir()
			stats, err := NewSelectiveExtractor(m, store, 0).SetBucket("test-bucket").
				BatchRestore(context.Background(), targets, dest)
			require.NoError(t, err)
			require.Zero(t, stats.Failed, "%v", stats.Errors)
			require.Equal(t, int64(len(targets)), stats.Restored)
			got, err := os.ReadFile(filepath.Join(dest, "c03", "f-041.txt"))
			require.NoError(t, err)
			assert.Equal(t, bytes.Repeat([]byte("cargoship-1621 chunk 03 file 041|"), 30), got)

			if honor {
				assert.Equal(t, frames, store.totalGets(), "each frame is sent once")
				assert.Equal(t, frameBytes, store.served)
			} else {
				for key := range objects {
					assert.Equal(t, 1, store.gets[key], "%s was sent once for each frame that holds a file", key)
				}
				assert.Equal(t, whole, store.served, "bytes served, against the chunks' %d", whole)
			}
			assert.Equal(t, store.totalGets(), stats.ChunksDownloaded, "ChunksDownloaded counts the GETs")
		})
	}
}
