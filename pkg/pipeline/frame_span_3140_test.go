package pipeline

import (
	"archive/tar"
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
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
	Path            string `json:"path"`
	Size            int64  `json:"size"`
	Length          int64  `json:"length"`
	PartIndex       int    `json:"part_index"`
	TotalParts      int    `json:"total_parts"`
	ChunkID         int    `json:"chunk_id"`
	ArchiveOffset   int64  `json:"archive_offset"`
	IsDuplicate     bool   `json:"is_duplicate"`
	DuplicateOfHash string `json:"duplicate_of_hash"`
}

type refManifest struct {
	Files  []refFile `json:"files"`
	Chunks []struct {
		ID     int        `json:"id"`
		Frames []refFrame `json:"frames"`
	} `json:"chunks"`
}

// refReadFile is the random-access read docs/reference/format/library-api.md
// describes, with none of CargoShip's readers. It returns the bytes and how
// many frames it read, 0 for a walk of the tar (refWalkTar).
//
// A frame read is a shortcut, taken only when all of these hold, and
// otherwise it walks the tar (the #3148 review, round 3):
//
//  1. len is the part's length for a split part, and the file's size
//     otherwise.
//  2. The frames fully cover [archive_offset-512, archive_offset+len), the
//     file's tar header and its data.
//  3. The 512-byte header that ends at archive_offset names the file: its
//     path, or for a split part {path}.part{N}.
//  4. The header's size field, when it isn't 0, equals len.
//
// An archive_offset of 0, or none, is no usable offset, and so is one that
// a balance before v0.42.0 kept, into the tar of the chunk the file left
// (#903), which 2 or 3 catches. For the read it takes each frame that
// overlaps that range, in order; fetches each one's [compressed_offset,
// compressed_offset+compressed_size) with a ranged read (obj.ReadAt, as a
// ranged GET); checks its SHA-256 against checksum; zstd-decodes it, a frame
// on its own; joins the decoded frames; checks 3 and 4; and slices at
// archive_offset minus the first frame's uncompressed_offset for len bytes.
// A header that names the file with another size fails, as BatchRestore
// fails it (#910, #2646): the archive holds other bytes than the manifest
// records. A reader may walk the tar instead.
func refReadFile(obj io.ReaderAt, objSize int64, frames []refFrame, f refFile) ([]byte, int, error) {
	walk := func() ([]byte, int, error) {
		b, err := refWalkTar(io.NewSectionReader(obj, 0, objSize), f)
		return b, 0, err
	}
	const block = 512
	n := f.Size
	if f.TotalParts > 1 {
		n = f.Length
	}
	if f.ArchiveOffset < block {
		return walk()
	}
	start, end := f.ArchiveOffset-block, f.ArchiveOffset+n
	var covering []refFrame
	for _, fr := range frames {
		if fr.UncompressedOffset < end && fr.UncompressedOffset+fr.UncompressedSize > start {
			covering = append(covering, fr)
		}
	}
	if !coversRange(covering, start, end) {
		return walk()
	}
	dec, err := zstd.NewReader(nil)
	if err != nil {
		return nil, 0, err
	}
	defer dec.Close()
	var joined []byte
	for i, fr := range covering {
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
	rel := f.ArchiveOffset - covering[0].UncompressedOffset
	hdr, err := tar.NewReader(bytes.NewReader(joined[rel-block : rel])).Next()
	if err != nil || hdr.Name != refMemberName(f) {
		return walk()
	}
	if hdr.Size != 0 && hdr.Size != n {
		return nil, len(covering), fmt.Errorf("%s: its tar header records %d bytes, and the manifest %d", f.Path,
			hdr.Size, n)
	}
	return joined[rel : rel+n], len(covering), nil
}

// coversRange reports whether frames, in order, tile [start, end) with no
// gap: the first begins at or before start, each begins where the one
// before it ends, and the last ends at or after end.
func coversRange(frames []refFrame, start, end int64) bool {
	if len(frames) == 0 || frames[0].UncompressedOffset > start {
		return false
	}
	for i := 1; i < len(frames); i++ {
		if frames[i].UncompressedOffset != frames[i-1].UncompressedOffset+frames[i-1].UncompressedSize {
			return false
		}
	}
	last := frames[len(frames)-1]
	return last.UncompressedOffset+last.UncompressedSize >= end
}

// refMemberName is the name of f's tar member: its path, or for a split
// part, {path}.part{N} (docs/reference/format/split-files.md).
func refMemberName(f refFile) string {
	if f.TotalParts > 1 {
		return fmt.Sprintf("%s.part%d", f.Path, f.PartIndex)
	}
	return f.Path
}

// refWalkTar reads f from the whole chunk object, a zstd stream of the
// chunk's tar, with no offset: it decodes the stream and walks the tar to
// f's member, by name (refMemberName), or for a duplicate, which has no
// member of its own, to the member whose SHA-256 is duplicate_of_hash.
func refWalkTar(obj io.Reader, f refFile) ([]byte, error) {
	dec, err := zstd.NewReader(obj)
	if err != nil {
		return nil, err
	}
	defer dec.Close()
	tr := tar.NewReader(dec)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil, fmt.Errorf("no member of the chunk holds %s", f.Path)
		}
		if err != nil {
			return nil, err
		}
		if !f.IsDuplicate && hdr.Name != refMemberName(f) {
			continue
		}
		b, err := io.ReadAll(tr)
		if err != nil {
			return nil, err
		}
		if sum := sha256.Sum256(b); f.IsDuplicate && hex.EncodeToString(sum[:]) != f.DuplicateOfHash {
			continue
		}
		return b, nil
	}
}

// frameSpanFile is a file of the 3140 fixture: its path and bytes, and for a
// duplicate, the file it duplicates. A split part (totalParts > 1) holds
// part partIndex, content, of a file of fullSize bytes.
type frameSpanFile struct {
	path       string
	content    []byte
	dupOf      string
	partIndex  int
	totalParts int
	fullSize   int64
}

// writeFramedChunk writes files, but for duplicates, which have no member of
// their own, into a tar the real framer frames at frameSize, as the archiver
// does, and returns the object, the frames and each member's data offset.
func writeFramedChunk(t *testing.T, frameSize int64, files []frameSpanFile) ([]byte, []manifest.FrameEntry,
	map[string]int64) {
	t.Helper()
	var buf bytes.Buffer
	fr := newTestFramer(t, &buf, frameSize)
	job := &Job{}
	s := &ArchiverStage{}
	for _, f := range files {
		if f.dupOf != "" {
			continue
		}
		hdr := &tar.Header{Name: f.path, Mode: 0o644, Size: int64(len(f.content))}
		if f.totalParts > 1 {
			// As the archiver writes a split part: {path}.part{N}, with its
			// CARGOSHIP.* PAX records.
			hdr.Name = fmt.Sprintf("%s.part%d", f.path, f.partIndex)
			hdr.PAXRecords = map[string]string{"CARGOSHIP.part_index": fmt.Sprint(f.partIndex),
				"CARGOSHIP.total_parts": fmt.Sprint(f.totalParts), "CARGOSHIP.original_path": f.path}
		}
		require.NoError(t, fr.tw.WriteHeader(hdr))
		fr.recordOffset(job, chunking.File{Path: f.path, PartIndex: f.partIndex, TotalParts: f.totalParts})
		require.NoError(t, s.copyFileFramed(fr.tw, fr, bytes.NewReader(f.content)))
		require.NoError(t, fr.maybeCut())
	}
	require.NoError(t, fr.tw.Close())
	require.NoError(t, fr.encoder.Close())
	fr.finalize()
	return buf.Bytes(), fr.frames, job.FileArchiveOffsets()
}

// TestFrameIndex_AFileSpanningThreeFramesReadsByTheDocumentedAlgorithm pins
// #3140. The format docs and FrameEntry's godoc said every file lies
// entirely within one frame, but the archiver cuts a frame wherever it fills,
// mid-file too (maybeCutMidFile, #502). Here the real framer, at 2 MiB frames,
// writes a chunk in which one file spans three frames, starting and ending
// inside one, and the next, smaller than a frame, straddles a cut. Its
// manifest also lists a duplicate (#970) and a file a balance moved, whose
// archive_offset is 0, no usable offset, and a file whose offset is another
// member's, as a balance before v0.42.0 left one it moved (#903): the tar
// header before it names another file (the #3148 review, round 2). Round 3
// adds a file whose offset is past the end of the chunk's tar, which the
// frames don't cover; one whose header records another size than the
// manifest's, as before #910; and a split part near the chunk's end, whose
// Size, the whole file's, runs past it, and whose Length doesn't. A reader
// that follows the docs' one rule, from the manifest's JSON, reads each file
// back byte for byte, by its frames or by walking the tar, and refuses the
// one whose size doesn't match.
func TestFrameIndex_AFileSpanningThreeFramesReadsByTheDocumentedAlgorithm(t *testing.T) {
	const frameSize = int64(2 << 20)
	files := []frameSpanFile{
		{path: "head.txt", content: randomBytes(t, 1000)},
		{path: "span.dat", content: randomBytes(t, 2*frameSize+frameSize*5/8)},
		{path: "small.dat", content: randomBytes(t, frameSize*3/4)},
		{path: "tail.txt", content: randomBytes(t, 3000)},
		{path: "moved.txt", content: randomBytes(t, 2000)},
		{path: "far.txt", content: randomBytes(t, 1000)},
		{path: "shrunk.txt", content: randomBytes(t, 1500)},
		{path: "big.bin", content: randomBytes(t, 3000), partIndex: 1, totalParts: 3, fullSize: 3 * frameSize},
	}
	files = append(files, frameSpanFile{path: "copy.txt", content: files[0].content, dupOf: "head.txt"})
	obj, chunkFrames, offsets := writeFramedChunk(t, frameSize, files)

	m := &manifest.Manifest{UploadID: "20261230-0123456789abcdef", Version: "2.3",
		Chunks: []manifest.ChunkEntry{{ID: 0, S3Key: "p/uploads/20261230-0123456789abcdef/shard-0/chunk-0.tar.zst",
			Frames: chunkFrames}}}
	for _, f := range files {
		key := chunking.File{Path: f.path, PartIndex: f.partIndex, TotalParts: f.totalParts}
		e := manifest.FileEntry{Path: f.path, Size: int64(len(f.content)), ChunkID: 0,
			ArchiveOffset: offsets[fileChecksumKey(key)]}
		if f.totalParts > 1 {
			e.Size, e.Offset, e.Length = f.fullSize, int64(f.partIndex)*int64(len(f.content)), int64(len(f.content))
			e.PartIndex, e.TotalParts = f.partIndex, f.totalParts
		}
		if f.dupOf != "" {
			sum := sha256.Sum256(f.content)
			e.IsDuplicate, e.DuplicateOfHash = true, hex.EncodeToString(sum[:])
		}
		m.Files = append(m.Files, e)
	}
	m.Files[3].ArchiveOffset = 0 // as pkg/pipeline/rebalance.go leaves a file a balance moves
	// As a balance before v0.42.0 left one it moved: the offset it had in its
	// source chunk, which here is head.txt's.
	m.Files[4].ArchiveOffset = offsets["head.txt"]
	// The #3148 review, round 3: an offset past the end of the chunk's tar,
	// as one into a larger chunk's is; and a header that names the file with
	// another size than the manifest's, as a file that changed while it was
	// uploaded, before #910, left one.
	last := chunkFrames[len(chunkFrames)-1]
	m.Files[5].ArchiveOffset = last.UncompressedOffset + last.UncompressedSize + 4096
	m.Files[6].Size = 1200
	data, err := m.ToJSON()
	require.NoError(t, err)
	var ref refManifest
	require.NoError(t, json.Unmarshal(data, &ref))
	require.Len(t, ref.Chunks, 1)
	frames := ref.Chunks[0].Frames
	require.Len(t, frames, 4, "the chunk is four frames")
	assert.Zero(t, ref.Files[8].ArchiveOffset, "a duplicate has no offset of its own")
	part := ref.Files[7]
	require.Equal(t, "big.bin", part.Path)
	assert.Greater(t, part.ArchiveOffset+part.Size, last.UncompressedOffset+last.UncompressedSize,
		"a split part's size, the whole file's, runs past the chunk's end; its length doesn't")
	assert.NotZero(t, ref.Files[4].ArchiveOffset, "moved.txt's offset isn't 0, but is head.txt's")

	framesHolding := func(f refFile) int {
		n := 0
		for _, fr := range frames {
			if fr.UncompressedOffset < f.ArchiveOffset+f.Size && f.ArchiveOffset < fr.UncompressedOffset+fr.UncompressedSize {
				n++
			}
		}
		return n
	}
	span, small := ref.Files[1], ref.Files[2]
	require.Equal(t, "span.dat", span.Path)
	assert.Equal(t, 3, framesHolding(span), "span.dat spans three frames")
	assert.Greater(t, span.ArchiveOffset, frames[0].UncompressedOffset, "span.dat starts inside its first frame")
	assert.Less(t, span.ArchiveOffset+span.Size, frames[2].UncompressedOffset+frames[2].UncompressedSize,
		"span.dat ends inside its last frame")
	require.Equal(t, "small.dat", small.Path)
	assert.Less(t, small.Size, frameSize, "small.dat is smaller than a frame")
	assert.Equal(t, 2, framesHolding(small), "and straddles a cut")

	wantFrames := map[string]int{"head.txt": 1, "span.dat": 3, "small.dat": 2, "big.bin": 1}
	for i, f := range ref.Files {
		t.Run(f.Path, func(t *testing.T) {
			got, n, err := refReadFile(bytes.NewReader(obj), int64(len(obj)), frames, f)
			if f.Path == "shrunk.txt" {
				// The header names it, with 1500 bytes, and the manifest
				// records 1200: refused, as BatchRestore refuses it (#910,
				// #2646).
				require.Error(t, err, "a header whose size isn't the manifest's")
				assert.Contains(t, err.Error(), "1500")
				return
			}
			require.NoError(t, err)
			assert.Equal(t, len(files[i].content), len(got), "the bytes read")
			assert.True(t, bytes.Equal(files[i].content, got), "it reads back byte for byte")
			assert.Equal(t, wantFrames[f.Path], n, "the frames read, 0 for a walk of the tar")
		})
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
