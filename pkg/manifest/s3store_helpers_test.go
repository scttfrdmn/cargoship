package manifest

import (
	"archive/tar"
	"bytes"
	"context"
	"fmt"
	"io"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/klauspost/compress/zstd"
	"github.com/stretchr/testify/require"
)

// s3Store serves objects like S3 does: a missing key is a typed NoSuchKey, and
// a Range is honored with a 206 Content-Range. It records the keys asked for.
type s3Store struct {
	objects map[string][]byte
	err     error // when set, returned for every missing key instead of NoSuchKey

	mu    sync.Mutex
	asked []string
}

func (s *s3Store) GetObject(_ context.Context, in *s3.GetObjectInput, _ ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	s.mu.Lock()
	s.asked = append(s.asked, *in.Key)
	s.mu.Unlock()
	data, ok := s.objects[*in.Key]
	if !ok {
		if s.err != nil {
			return nil, s.err
		}
		return nil, &types.NoSuchKey{Message: &[]string{"The specified key does not exist."}[0]}
	}
	if in.Range == nil {
		return &s3.GetObjectOutput{Body: io.NopCloser(bytes.NewReader(data))}, nil
	}
	var start, end int64
	if _, err := fmt.Sscanf(*in.Range, "bytes=%d-%d", &start, &end); err != nil {
		return nil, err
	}
	cr := fmt.Sprintf("bytes %d-%d/%d", start, end, len(data))
	return &s3.GetObjectOutput{Body: io.NopCloser(bytes.NewReader(data[start : end+1])), ContentRange: &cr}, nil
}

func (s *s3Store) askedFor() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.asked...)
}

// oneChunkKey is a chunk key as the manifest records it: relative to the
// prefix.
const oneChunkKey = "uploads/20261128-legacy/shard-0/chunk-0.tar.zst"

var oneChunkFiles = []framedFile{
	{"data/a.txt", bytes.Repeat([]byte("cargoship-legacy-a-"), 2000)},
	{"data/b.txt", bytes.Repeat([]byte("cargoship-legacy-b-"), 2000)},
}

// oneChunkArchive returns a one-chunk manifest recorded under "backups", and
// its chunk's object. framed selects a format-2.1 framed chunk (the ranged
// restore path) over a plain one (the whole-chunk path).
func oneChunkArchive(t *testing.T, framed bool) (*Manifest, []byte) {
	t.Helper()
	var object []byte
	var frames []FrameEntry
	offsets := map[string]int64{}
	if framed {
		object, frames, offsets = buildStdlibFramedChunk(t, oneChunkFiles, 16*1024)
	} else {
		var tarBuf bytes.Buffer
		tw := tar.NewWriter(&tarBuf)
		for _, f := range oneChunkFiles {
			require.NoError(t, tw.WriteHeader(&tar.Header{Name: f.name, Mode: 0o644, Size: int64(len(f.content))}))
			_, err := tw.Write(f.content)
			require.NoError(t, err)
		}
		require.NoError(t, tw.Close())
		var zbuf bytes.Buffer
		enc, err := zstd.NewWriter(&zbuf)
		require.NoError(t, err)
		_, err = enc.Write(tarBuf.Bytes())
		require.NoError(t, err)
		require.NoError(t, enc.Close())
		object = zbuf.Bytes()
	}
	m := framedManifest(oneChunkKey, oneChunkFiles, frames, offsets)
	m.Prefix = "backups"
	m.ChecksumAlgorithm = ChecksumAlgorithmSHA256
	m.Chunks[0].CompressedSize = int64(len(object))
	if !framed {
		m.Chunks[0].Checksum = sha256hex(object)
		m.FormatFeatures = nil
	}
	for i := range m.Files {
		m.Files[i].Checksum = sha256hex(oneChunkFiles[i].content)
	}
	return m, object
}
