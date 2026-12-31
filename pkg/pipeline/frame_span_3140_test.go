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
	Checksum        string `json:"checksum"`
	S3Key           string `json:"s3_key"`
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
		S3Key  string     `json:"s3_key"`
		Frames []refFrame `json:"frames"`
	} `json:"chunks"`
}

// refChunk is a chunk's object and its frame index, as a reader fetches
// them by the chunk's s3_key.
type refChunk struct {
	obj    []byte
	frames []refFrame
}

// refReadFile is the read docs/reference/format/library-api.md describes,
// with none of CargoShip's readers. It reads f from the chunk its s3_key
// names, of chunks, and returns the bytes and how many frames it read, 0 for
// a walk of the tar (refWalkTar). An s3_key that names none of them, as an
// empty one names none, fails the file: its chunk is unknown, as for a
// duplicate whose original Builder.PatchDuplicateLocations didn't find
// stored, which keeps the scan's empty one (the #3148 review, round 5).
//
// A frame read is a shortcut, taken only when all of these hold, and
// otherwise it walks the tar (the #3148 review, round 3):
//
//  1. len is the part's length for a split part (total_parts above 1)
//     that records one, and the file's size otherwise (refLen).
//  2. The frames fully cover [archive_offset-512, archive_offset+len), the
//     file's tar header and its data.
//  3. The 512-byte header that ends at archive_offset names the file: its
//     path, or for a split part {path}.part{N}.
//  4. The header's size field isn't 0, unless len is 0: a 0 for a file that
//     isn't empty may be a size in a PAX record, which the 512 bytes don't
//     hold, so the walk reads it (the #3148 review, rounds 4 and 5).
//
// An archive_offset of 0, or none, is no usable offset, and so is one that
// a balance before v0.42.0 kept, into the tar of the chunk the file left
// (#903), which 2 or 3 catches. For the read it takes each frame that
// overlaps that range, in order; fetches each one's [compressed_offset,
// compressed_offset+compressed_size) with a ranged read (ReadAt, as a ranged
// GET); checks its SHA-256 against checksum; zstd-decodes it, a frame on its
// own; joins the decoded frames; checks 3 and 4; and slices at
// archive_offset minus the first frame's uncompressed_offset for len bytes.
// A header that names the file with a size that is neither len nor 0 fails
// the file, as BatchRestore's writeFrameFile fails it (#910, #2646): the
// archive holds other bytes than the manifest records. Each check of the
// frame read is writeFrameFile's.
func refReadFile(chunks map[string]refChunk, f refFile) ([]byte, int, error) {
	c, ok := chunks[f.S3Key]
	if !ok {
		return nil, 0, fmt.Errorf("%s: its s3_key %q names no chunk", f.Path, f.S3Key)
	}
	obj := bytes.NewReader(c.obj)
	walk := func() ([]byte, int, error) {
		b, err := refWalkTar(obj, f)
		return b, 0, err
	}
	const block = 512
	n := refLen(f)
	if f.ArchiveOffset < block {
		return walk()
	}
	start, end := f.ArchiveOffset-block, f.ArchiveOffset+n
	var covering []refFrame
	for _, fr := range c.frames {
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
	if err != nil || hdr.Name != refMemberName(f) || (hdr.Size == 0 && n != 0) {
		return walk()
	}
	if hdr.Size != n {
		return nil, len(covering), fmt.Errorf("%s: its tar header records %d bytes, and the manifest %d", f.Path,
			hdr.Size, n)
	}
	return joined[rel : rel+n], len(covering), nil
}

// refLen is the size of f's tar member: a split part's length, when it
// records one, else the file's size, as BatchRestore's recordedMemberSize.
func refLen(f refFile) int64 {
	if f.TotalParts > 1 && f.Length > 0 {
		return f.Length
	}
	return f.Size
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
// f's member, by name (refMemberName). A member of that name whose size
// isn't refLen's fails the file, as BatchRestore's checkMemberSize fails it:
// the archive holds other bytes than the manifest records (the #3148
// review, round 5). So does a walk that finds no member for f, as
// BatchRestore's missingEntriesError.
//
// A duplicate has no member of its own. Its member is a regular one of its
// size whose SHA-256 is its duplicate_of_hash, or its checksum when it
// records no duplicate_of_hash (duplicateHash), as BatchRestore's
// extractChunk matches it (the #3148 review, round 4).
func refWalkTar(obj io.Reader, f refFile) ([]byte, error) {
	want := f.DuplicateOfHash
	if want == "" {
		want = f.Checksum
	}
	n := refLen(f)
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
		if f.IsDuplicate && (hdr.Typeflag != tar.TypeReg || hdr.Size != f.Size) {
			continue
		}
		if hdr.Size != n {
			return nil, fmt.Errorf("%s: the archive holds %d bytes, but the manifest records %d", f.Path, hdr.Size, n)
		}
		b, err := io.ReadAll(tr)
		if err != nil {
			return nil, err
		}
		if sum := sha256.Sum256(b); f.IsDuplicate && hex.EncodeToString(sum[:]) != want {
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
	// paxSize writes the member's size in a PAX record, with 0 in its
	// header's own size field, as a tar writer does for one too large for
	// that field.
	paxSize bool
}

// paxSizeHeaders returns the tar blocks of a member named name whose size,
// size, is in a PAX record: a PAX extended header whose record says so, and
// a ustar header whose own size field is 0. Go's tar writer puts the size
// there only for a member of 8 GiB or more, and refuses a "size" record it is
// given, so the test writes the blocks itself.
func paxSizeHeaders(t *testing.T, name string, size int64) []byte {
	t.Helper()
	record := func(kv string) string {
		// A PAX record is "<len> <key>=<value>\n", len counting itself.
		for n := len(kv) + 3; ; n++ {
			if r := fmt.Sprintf("%d %s\n", n, kv); len(r) == n {
				return r
			}
		}
	}
	rec := record(fmt.Sprintf("size=%d", size))
	block := func(name string, size int64, flag byte) []byte {
		b := make([]byte, 512)
		copy(b[0:100], name)
		copy(b[100:108], "0000644\x00")
		copy(b[108:116], "0000000\x00")
		copy(b[116:124], "0000000\x00")
		copy(b[124:136], fmt.Sprintf("%011o\x00", size))
		copy(b[136:148], "00000000000\x00")
		b[156] = flag
		copy(b[257:265], "ustar\x0000")
		copy(b[148:156], "        ")
		var sum int64
		for _, c := range b {
			sum += int64(c)
		}
		copy(b[148:156], fmt.Sprintf("%06o\x00 ", sum))
		return b
	}
	out := block("PaxHeaders.0/"+name, int64(len(rec)), tar.TypeXHeader)
	data := make([]byte, (len(rec)+511)/512*512)
	copy(data, rec)
	out = append(out, data...)
	return append(out, block(name, 0, tar.TypeReg)...)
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
		if f.paxSize {
			// The blocks go under the tar writer, which has written its last
			// member's padding, so the next header it writes follows them.
			require.NoError(t, fr.tw.Flush())
			_, err := fr.cwU.Write(paxSizeHeaders(t, f.path, int64(len(f.content))))
			require.NoError(t, err)
			fr.recordOffset(job, chunking.File{Path: f.path})
			padded := make([]byte, (len(f.content)+511)/512*512)
			copy(padded, f.content)
			_, err = fr.cwU.Write(padded)
			require.NoError(t, err)
			require.NoError(t, fr.maybeCut())
			continue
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
// Size, the whole file's, runs past it, and whose Length doesn't. Round 4
// adds a file whose size is in a PAX record, with 0 in its header's size
// field, which is walked, as writeFrameFile walks it; and a duplicate that
// records no duplicate_of_hash, found by its checksum among two members of
// its size. Round 5 adds a member whose header's size field is 0, with no
// PAX record, for a file the manifest records 1500 bytes of, which the walk
// refuses, as checkMemberSize does; and a duplicate whose empty s3_key names
// no chunk. A reader that follows the docs' one rule, from the manifest's
// JSON, reads each other file back byte for byte, by its frames or by
// walking the tar, and refuses shrunk.txt, zero.dat and orphan.txt.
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
		{path: "pax.dat", content: randomBytes(t, 1200), paxSize: true},
		{path: "zero.dat"},
		{path: "big.bin", content: randomBytes(t, 3000), partIndex: 1, totalParts: 3, fullSize: 3 * frameSize},
	}
	files = append(files, frameSpanFile{path: "copy.txt", content: files[0].content, dupOf: "head.txt"},
		frameSpanFile{path: "copy2.txt", content: files[5].content, dupOf: "far.txt"},
		frameSpanFile{path: "orphan.txt", content: files[0].content, dupOf: "head.txt"})
	obj, chunkFrames, offsets := writeFramedChunk(t, frameSize, files)

	m := &manifest.Manifest{UploadID: "20261230-0123456789abcdef", Version: "2.3",
		Chunks: []manifest.ChunkEntry{{ID: 0, S3Key: "p/uploads/20261230-0123456789abcdef/shard-0/chunk-0.tar.zst",
			Frames: chunkFrames}}}
	chunkKey := m.Chunks[0].S3Key
	for _, f := range files {
		key := chunking.File{Path: f.path, PartIndex: f.partIndex, TotalParts: f.totalParts}
		e := manifest.FileEntry{Path: f.path, Size: int64(len(f.content)), ChunkID: 0, S3Key: chunkKey,
			ArchiveOffset: offsets[fileChecksumKey(key)]}
		if f.totalParts > 1 {
			e.Size, e.Offset, e.Length = f.fullSize, int64(f.partIndex)*int64(len(f.content)), int64(len(f.content))
			e.PartIndex, e.TotalParts = f.partIndex, f.totalParts
		}
		if f.dupOf != "" {
			// As Builder.PatchDuplicateLocations leaves one: at its
			// original's chunk, which original_* name too.
			sum := sha256.Sum256(f.content)
			e.IsDuplicate, e.DuplicateOfHash = true, hex.EncodeToString(sum[:])
			e.OriginalS3Key, e.OriginalChunkID = chunkKey, 0
		}
		m.Files = append(m.Files, e)
	}
	entry := func(path string) *manifest.FileEntry {
		for i := range m.Files {
			if m.Files[i].Path == path {
				return &m.Files[i]
			}
		}
		t.Fatalf("no entry for %s", path)
		return nil
	}
	// The #3148 review, round 4: a duplicate that records no
	// duplicate_of_hash, whose hash is then its checksum (duplicateHash).
	// Two members, head.txt and far.txt, have its size. Its s3_key is set
	// here, as another writer may set it: PatchDuplicateLocations finds an
	// original by duplicate_of_hash, so it leaves such a duplicate as it is.
	copy2 := entry("copy2.txt")
	copy2.Checksum, copy2.DuplicateOfHash = copy2.DuplicateOfHash, ""
	entry("tail.txt").ArchiveOffset = 0 // as pkg/pipeline/rebalance.go leaves a file a balance moves
	// As a balance before v0.42.0 left one it moved: the offset it had in its
	// source chunk, which here is head.txt's.
	entry("moved.txt").ArchiveOffset = offsets["head.txt"]
	// The #3148 review, round 3: an offset past the end of the chunk's tar,
	// as one into a larger chunk's is; and a header that names the file with
	// another size than the manifest's, as a file that changed while it was
	// uploaded, before #910, left one.
	last := chunkFrames[len(chunkFrames)-1]
	entry("far.txt").ArchiveOffset = last.UncompressedOffset + last.UncompressedSize + 4096
	entry("shrunk.txt").Size = 1200
	// The #3148 review, round 5: a header whose size field is 0, with no PAX
	// record, for a file the manifest records 1500 bytes of. Rule 4 sends it
	// to the walk, which finds a member of 0 bytes. And a duplicate as
	// PatchDuplicateLocations leaves one whose original it didn't find
	// stored (manifest.go): the scan's placeholder location, an empty s3_key
	// and chunk -1 (scanner.go).
	entry("zero.dat").Size = 1500
	orphan := entry("orphan.txt")
	orphan.S3Key, orphan.ChunkID, orphan.ShardID = "", -1, -1
	orphan.OriginalS3Key, orphan.OriginalChunkID, orphan.OriginalShardID = "", -1, -1
	data, err := m.ToJSON()
	require.NoError(t, err)
	var ref refManifest
	require.NoError(t, json.Unmarshal(data, &ref))
	require.Len(t, ref.Chunks, 1)
	frames := ref.Chunks[0].Frames
	require.Len(t, frames, 4, "the chunk is four frames")
	refEntry := func(path string) refFile {
		for _, f := range ref.Files {
			if f.Path == path {
				return f
			}
		}
		t.Fatalf("no entry for %s", path)
		return refFile{}
	}
	assert.Zero(t, refEntry("copy.txt").ArchiveOffset, "a duplicate has no offset of its own")
	assert.Empty(t, refEntry("copy2.txt").DuplicateOfHash, "copy2.txt records no duplicate_of_hash")
	assert.Empty(t, refEntry("orphan.txt").S3Key, "orphan.txt records no s3_key")
	zero := refEntry("zero.dat")
	assert.LessOrEqual(t, zero.ArchiveOffset+zero.Size, last.UncompressedOffset+last.UncompressedSize,
		"the frames cover zero.dat's range, so rule 4, not 2, sends it to the walk")
	part := refEntry("big.bin")
	assert.Greater(t, part.ArchiveOffset+part.Size, last.UncompressedOffset+last.UncompressedSize,
		"a split part's size, the whole file's, runs past the chunk's end; its length doesn't")
	assert.NotZero(t, refEntry("moved.txt").ArchiveOffset, "moved.txt's offset isn't 0, but is head.txt's")

	framesHolding := func(f refFile) int {
		n := 0
		for _, fr := range frames {
			if fr.UncompressedOffset < f.ArchiveOffset+f.Size && f.ArchiveOffset < fr.UncompressedOffset+fr.UncompressedSize {
				n++
			}
		}
		return n
	}
	span, small := refEntry("span.dat"), refEntry("small.dat")
	assert.Equal(t, 3, framesHolding(span), "span.dat spans three frames")
	assert.Greater(t, span.ArchiveOffset, frames[0].UncompressedOffset, "span.dat starts inside its first frame")
	assert.Less(t, span.ArchiveOffset+span.Size, frames[2].UncompressedOffset+frames[2].UncompressedSize,
		"span.dat ends inside its last frame")
	assert.Less(t, small.Size, frameSize, "small.dat is smaller than a frame")
	assert.Equal(t, 2, framesHolding(small), "and straddles a cut")

	// The reader fetches a chunk by its s3_key, and a duplicate's is its
	// original's.
	chunks := map[string]refChunk{ref.Chunks[0].S3Key: {obj: obj, frames: frames}}
	wantFrames := map[string]int{"head.txt": 1, "span.dat": 3, "small.dat": 2, "big.bin": 1}
	// The files the reader refuses, and what it says. shrunk.txt's header
	// names it with 1500 bytes, and the manifest records 1200, as
	// BatchRestore's writeFrameFile refuses it (#910, #2646). zero.dat's
	// member, walked to, holds 0 bytes, and the manifest records 1500, as
	// checkMemberSize refuses it. orphan.txt's empty s3_key names no chunk.
	wantErr := map[string][]string{"shrunk.txt": {"1500"}, "zero.dat": {"holds 0 bytes", "1500"},
		"orphan.txt": {"names no chunk"}}
	for i, f := range ref.Files {
		t.Run(f.Path, func(t *testing.T) {
			got, n, err := refReadFile(chunks, f)
			if want, ok := wantErr[f.Path]; ok {
				require.Error(t, err, "%s is refused", f.Path)
				for _, w := range want {
					assert.Contains(t, err.Error(), w)
				}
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
