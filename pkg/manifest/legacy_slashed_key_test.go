package manifest

import (
	"archive/tar"
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	"github.com/klauspost/compress/zstd"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLegacySlashedKey(t *testing.T) {
	tests := []struct {
		name, prefix, key, want string
		ok                      bool
	}{
		{"recorded with a trailing slash", "p/", "p/uploads/u/shard-0/chunk-0.tar.zst", "p//uploads/u/shard-0/chunk-0.tar.zst", true},
		{"normalized read prefix", "p", "p/uploads/u/shard-0/chunk-0.tar.zst", "p//uploads/u/shard-0/chunk-0.tar.zst", true},
		{"surrounding slashes", "/a/b/", "a/b/uploads/u/chunk-0.tar.zst", "a/b//uploads/u/chunk-0.tar.zst", true},
		{"bucket root", "", "uploads/u/chunk-0.tar.zst", "", false},
		{"slash-only prefix", "/", "uploads/u/chunk-0.tar.zst", "", false},
		{"key outside the prefix", "p/", "q/uploads/u/chunk-0.tar.zst", "", false},
		{"key is the prefix", "p/", "p", "", false},
		{"already slashed", "p", "p//uploads/u/chunk-0.tar.zst", "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := LegacySlashedKey(tt.prefix, tt.key)
			assert.Equal(t, tt.ok, ok)
			assert.Equal(t, tt.want, got)
		})
	}
}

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

// legacyChunkKey is a chunk key as the manifest records it: relative to the
// prefix.
const legacyChunkKey = "uploads/20261128-legacy/shard-0/chunk-0.tar.zst"

var legacyFiles = []framedFile{
	{"data/a.txt", bytes.Repeat([]byte("cargoship-legacy-a-"), 2000)},
	{"data/b.txt", bytes.Repeat([]byte("cargoship-legacy-b-"), 2000)},
}

// legacySlashedArchive returns a one-chunk manifest recorded under "backups/",
// as a pre-#1012 sync to s3://b/backups/ wrote it, and a store holding its
// chunk only where that sync put it: "backups//uploads/…". framed selects a
// format-2.1 framed chunk (the ranged restore path) over a plain one (the
// whole-chunk path).
func legacySlashedArchive(t *testing.T, framed bool) (*Manifest, *s3Store) {
	t.Helper()
	var object []byte
	var frames []FrameEntry
	offsets := map[string]int64{}
	if framed {
		object, frames, offsets = buildStdlibFramedChunk(t, legacyFiles, 16*1024)
	} else {
		var tarBuf bytes.Buffer
		tw := tar.NewWriter(&tarBuf)
		for _, f := range legacyFiles {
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
	m := framedManifest(legacyChunkKey, legacyFiles, frames, offsets)
	m.Prefix = "backups/"
	m.ChecksumAlgorithm = ChecksumAlgorithmSHA256
	m.Chunks[0].CompressedSize = int64(len(object))
	if !framed {
		m.Chunks[0].Checksum = sha256hex(object)
		m.FormatFeatures = nil
	}
	for i := range m.Files {
		m.Files[i].Checksum = sha256hex(legacyFiles[i].content)
	}
	return m, &s3Store{objects: map[string][]byte{"backups//uploads/20261128-legacy/shard-0/chunk-0.tar.zst": object}}
}

// TestBatchRestore_LegacySlashedPrefix is #1105 for restore: chunks stored at
// "backups//uploads/…" restore, on the whole-chunk and the ranged path, whether
// the read prefix is the recorded "backups/" or the normalized "backups".
func TestBatchRestore_LegacySlashedPrefix(t *testing.T) {
	for _, framed := range []bool{false, true} {
		for _, readPrefix := range []string{"", "backups/", "backups"} {
			t.Run(fmt.Sprintf("framed=%v/read=%q", framed, readPrefix), func(t *testing.T) {
				m, store := legacySlashedArchive(t, framed)
				se := NewSelectiveExtractor(m, store, 0)
				if readPrefix != "" {
					se.SetPrefix(readPrefix)
				}
				dest := t.TempDir()
				stats, err := se.BatchRestore(context.Background(), []string{"data/a.txt", "data/b.txt"}, dest)
				require.NoError(t, err)
				require.Equal(t, int64(0), stats.Failed, "errors: %v", stats.Errors)
				assert.Equal(t, int64(2), stats.Restored)
				for _, f := range legacyFiles {
					got, err := os.ReadFile(filepath.Join(dest, filepath.FromSlash(f.name)))
					require.NoError(t, err)
					assert.Equal(t, f.content, got, "%s must restore byte-identical", f.name)
				}
				assert.Contains(t, store.askedFor(), "backups/uploads/20261128-legacy/shard-0/chunk-0.tar.zst",
					"the resolved key is tried first")
				assert.Contains(t, store.askedFor(), "backups//uploads/20261128-legacy/shard-0/chunk-0.tar.zst")
			})
		}
	}
}

// TestDeepVerify_LegacySlashedPrefix is #1105 for verify --deep.
func TestDeepVerify_LegacySlashedPrefix(t *testing.T) {
	for _, framed := range []bool{false, true} {
		t.Run(fmt.Sprintf("framed=%v", framed), func(t *testing.T) {
			m, store := legacySlashedArchive(t, framed)
			dv := NewDeepVerifier(m, store).SetPrefix("backups/")
			chunks, err := dv.VerifyChunks(context.Background())
			require.NoError(t, err)
			assert.True(t, chunks.Passed(), "chunks: %+v", chunks.Chunks)
			files, err := dv.VerifyFiles(context.Background())
			require.NoError(t, err)
			assert.True(t, files.Passed(), "files: %+v", files.Files)
			assert.Equal(t, 2, files.OK)
		})
	}
}

// TestLegacySlashedPrefix_MissingAtBoth: a chunk at neither location still
// fails restore and verify, and the error names both keys. Each of its files is
// counted missing once.
func TestLegacySlashedPrefix_MissingAtBoth(t *testing.T) {
	m, store := legacySlashedArchive(t, false)
	store.objects = map[string][]byte{}

	stats, err := NewSelectiveExtractor(m, store, 0).BatchRestore(context.Background(), []string{"data/a.txt", "data/b.txt"}, t.TempDir())
	require.NoError(t, err)
	assert.Equal(t, int64(2), stats.Failed)
	assert.Equal(t, int64(0), stats.Restored)
	require.NotEmpty(t, stats.Errors)
	assert.Contains(t, stats.Errors[0], "backups//uploads/20261128-legacy/shard-0/chunk-0.tar.zst")

	dv := NewDeepVerifier(m, store)
	chunks, err := dv.VerifyChunks(context.Background())
	require.NoError(t, err)
	assert.Equal(t, 1, chunks.Missing)
	assert.Contains(t, chunks.Chunks[0].Err, "backups//uploads/20261128-legacy/shard-0/chunk-0.tar.zst")
	files, err := dv.VerifyFiles(context.Background())
	require.NoError(t, err)
	assert.False(t, files.Passed())
	assert.Equal(t, 2, files.Missing, "two files, each missing once")
	assert.Len(t, files.Files, 2)
}

// TestLegacySlashedPrefix_Fallback: the second location is tried only under a
// non-empty prefix, so a bucket-root archive is fetched once. It is tried for
// a NotFound and for an AccessDenied, which S3 returns for a missing key to a
// caller without s3:ListBucket (#1637); a miss at both reports the 403 the
// key got.
func TestLegacySlashedPrefix_Fallback(t *testing.T) {
	denied := &smithy.GenericAPIError{Code: "AccessDenied", Message: "denied"}
	tests := []struct {
		name   string
		prefix string
		err    error
		asked  int
	}{
		{"bucket root", "", nil, 1},
		{"access denied", "backups/", denied, 2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m, store := legacySlashedArchive(t, false)
			m.Prefix = tt.prefix
			store.objects, store.err = map[string][]byte{}, tt.err

			stats, err := NewSelectiveExtractor(m, store, 0).BatchRestore(context.Background(), []string{"data/a.txt"}, t.TempDir())
			require.NoError(t, err)
			assert.Equal(t, int64(1), stats.Failed)
			assert.Len(t, store.askedFor(), tt.asked, "asked for %v", store.askedFor())
			if tt.err != nil {
				require.NotEmpty(t, stats.Errors)
				assert.Contains(t, stats.Errors[0], "AccessDenied")
				assert.NotContains(t, stats.Errors[0], "either", "the key's 403, as it is")
			}

			store.asked = nil
			res, err := NewDeepVerifier(m, store).VerifyChunks(context.Background())
			require.NoError(t, err)
			assert.Equal(t, 1, res.Missing)
			assert.Len(t, store.askedFor(), tt.asked, "asked for %v", store.askedFor())
		})
	}
}

// TestSelectiveExtractor_AlternateObjectKeys_Slashed: the pre-flight's
// pre-#1012 location for a resolved key follows the read prefix, like the
// downloads.
func TestSelectiveExtractor_AlternateObjectKeys_Slashed(t *testing.T) {
	m := &Manifest{Prefix: "orig/", Bucket: "b", Version: ManifestVersion}
	se := NewSelectiveExtractor(m, &s3Store{}, 0)

	assert.Equal(t, []string{"orig//uploads/u/chunk-0.tar.zst"}, se.AlternateObjectKeys("orig/uploads/u/chunk-0.tar.zst"))

	se.SetPrefix("moved")
	assert.Equal(t, []string{"moved//uploads/u/chunk-0.tar.zst"}, se.AlternateObjectKeys("moved/uploads/u/chunk-0.tar.zst"))

	se.SetPrefix("")
	assert.Empty(t, se.AlternateObjectKeys("uploads/u/chunk-0.tar.zst"), "a bucket-root read has no legacy location")
}
