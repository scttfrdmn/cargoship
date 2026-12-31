package pipeline

import (
	"archive/tar"
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"testing"

	"github.com/klauspost/compress/zstd"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/chunking"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// refFrame, refFile and refManifest are the manifest fields the format docs
// name for a random-access read, declared as a reader outside CargoShip
// declares them, from the JSON names alone (docs/reference/format/manifest.md).
type refFrame struct {
	CompressedOffset   int64  `json:"compressed_offset"`
	CompressedSize     int64  `json:"compressed_size"`
	UncompressedOffset int64  `json:"uncompressed_offset"`
	UncompressedSize   int64  `json:"uncompressed_size"`
	Checksum           string `json:"checksum"`
}

type refFile struct {
	Path          string `json:"path"`
	Size          int64  `json:"size"`
	ChunkID       int    `json:"chunk_id"`
	ArchiveOffset int64  `json:"archive_offset"`
}

type refManifest struct {
	Files  []refFile `json:"files"`
	Chunks []struct {
		ID     int        `json:"id"`
		Frames []refFrame `json:"frames"`
	} `json:"chunks"`
}

// refReadFile is the random-access read docs/reference/format/library-api.md
// describes, with none of CargoShip's readers: take every frame whose
// uncompressed span overlaps the file's [archive_offset, archive_offset+size),
// in order; fetch each one's [compressed_offset, compressed_offset+
// compressed_size) with a ranged read (obj.ReadAt, as a ranged GET); check its
// SHA-256 against checksum; zstd-decode it, a frame on its own; join the
// decoded frames; and slice at archive_offset minus the first frame's
// uncompressed_offset for size bytes. It returns the bytes and how many frames
// it read.
func refReadFile(obj io.ReaderAt, frames []refFrame, f refFile) ([]byte, int, error) {
	dec, err := zstd.NewReader(nil)
	if err != nil {
		return nil, 0, err
	}
	defer dec.Close()
	start, end := f.ArchiveOffset, f.ArchiveOffset+f.Size
	var covering []refFrame
	for _, fr := range frames {
		if fr.UncompressedOffset < end && fr.UncompressedOffset+fr.UncompressedSize > start {
			covering = append(covering, fr)
		}
	}
	if len(covering) == 0 || covering[0].UncompressedOffset > start ||
		covering[len(covering)-1].UncompressedOffset+covering[len(covering)-1].UncompressedSize < end {
		return nil, 0, fmt.Errorf("the frames don't cover [%d, %d)", start, end)
	}
	var joined []byte
	for i, fr := range covering {
		if i > 0 && fr.UncompressedOffset != covering[i-1].UncompressedOffset+covering[i-1].UncompressedSize {
			return nil, 0, fmt.Errorf("frame %d doesn't follow the one before it", i)
		}
		comp := make([]byte, fr.CompressedSize)
		if _, err := obj.ReadAt(comp, fr.CompressedOffset); err != nil {
			return nil, 0, fmt.Errorf("ranged read of frame %d: %w", i, err)
		}
		if sum := sha256.Sum256(comp); hex.EncodeToString(sum[:]) != fr.Checksum {
			return nil, 0, fmt.Errorf("frame %d's bytes don't match its checksum", i)
		}
		plain, err := dec.DecodeAll(comp, nil)
		if err != nil {
			return nil, 0, fmt.Errorf("decode frame %d: %w", i, err)
		}
		if int64(len(plain)) != fr.UncompressedSize {
			return nil, 0, fmt.Errorf("frame %d decodes to %d bytes, not %d", i, len(plain), fr.UncompressedSize)
		}
		joined = append(joined, plain...)
	}
	rel := start - covering[0].UncompressedOffset
	return joined[rel : rel+f.Size], len(covering), nil
}

// TestFrameIndex_AFileSpanningThreeFramesReadsByTheDocumentedAlgorithm pins
// #3140. The format docs and FrameEntry's godoc said every file lies
// entirely within one frame, but the archiver cuts a frame mid-file once it
// fills (maybeCutMidFile, #502). Here the real framer writes a chunk in which
// one file, between two small ones, spans three frames, starting and ending
// inside one. A reader that follows the docs, from the manifest's JSON, reads
// each file back byte for byte.
func TestFrameIndex_AFileSpanningThreeFramesReadsByTheDocumentedAlgorithm(t *testing.T) {
	const frameSize = int64(64 * 1024)
	files := []struct {
		path    string
		content []byte
	}{
		{"head.txt", randomBytes(t, 1000)},
		{"span.dat", randomBytes(t, 2*frameSize+20000)},
		{"tail.txt", randomBytes(t, 3000)},
	}
	var buf bytes.Buffer
	fr := newTestFramer(t, &buf, frameSize)
	job := &Job{}
	s := &ArchiverStage{}
	for _, f := range files {
		require.NoError(t, fr.tw.WriteHeader(&tar.Header{Name: f.path, Mode: 0o644, Size: int64(len(f.content))}))
		fr.recordOffset(job, chunking.File{Path: f.path})
		require.NoError(t, s.copyFileFramed(fr.tw, fr, bytes.NewReader(f.content)))
		require.NoError(t, fr.maybeCut())
	}
	require.NoError(t, fr.tw.Close())
	require.NoError(t, fr.encoder.Close())
	fr.finalize()

	offsets := job.FileArchiveOffsets()
	m := &manifest.Manifest{UploadID: "20261230-0123456789abcdef", Version: "2.3",
		Chunks: []manifest.ChunkEntry{{ID: 0, S3Key: "p/uploads/20261230-0123456789abcdef/shard-0/chunk-0.tar.zst",
			Frames: fr.frames}}}
	for _, f := range files {
		m.Files = append(m.Files, manifest.FileEntry{Path: f.path, Size: int64(len(f.content)), ChunkID: 0,
			ArchiveOffset: offsets[f.path]})
	}
	data, err := m.ToJSON()
	require.NoError(t, err)
	var ref refManifest
	require.NoError(t, json.Unmarshal(data, &ref))
	require.Len(t, ref.Chunks, 1)
	frames := ref.Chunks[0].Frames
	require.Len(t, frames, 3, "the chunk is three frames")

	span := ref.Files[1]
	require.Equal(t, "span.dat", span.Path)
	for i, f := range frames {
		assert.False(t, f.UncompressedOffset <= span.ArchiveOffset &&
			span.ArchiveOffset+span.Size <= f.UncompressedOffset+f.UncompressedSize,
			"frame %d holds all of span.dat, which should span frames", i)
	}
	assert.Greater(t, span.ArchiveOffset, frames[0].UncompressedOffset, "span.dat starts inside its first frame")
	last := frames[len(frames)-1]
	assert.Less(t, span.ArchiveOffset+span.Size, last.UncompressedOffset+last.UncompressedSize,
		"span.dat ends inside its last frame")

	obj := bytes.NewReader(buf.Bytes())
	for i, f := range ref.Files {
		got, n, err := refReadFile(obj, frames, f)
		require.NoError(t, err, f.Path)
		assert.Equal(t, len(files[i].content), len(got), "%s: the bytes read", f.Path)
		assert.True(t, bytes.Equal(files[i].content, got), "%s reads back byte for byte", f.Path)
		if f.Path == "span.dat" {
			assert.Equal(t, 3, n, "span.dat is read from three frames")
		}
	}
}

// randomBytes returns n random bytes, which zstd can't shrink, so a frame's
// compressed span is about its uncompressed one.
func randomBytes(t *testing.T, n int64) []byte {
	t.Helper()
	b := make([]byte, n)
	_, err := rand.Read(b)
	require.NoError(t, err)
	return b
}
