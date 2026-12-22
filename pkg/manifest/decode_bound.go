package manifest

import (
	"errors"
	"fmt"
	"io"
	"math"
	"sync"
)

// The allowances chunkDecodeBound gives a chunk's tar stream over the file
// bytes its entry records.
const (
	// decodeMemberOverhead is a member's: its tar header, PAX records (a
	// long or non-ASCII name, a large size, a split part's records) and the
	// padding to its next 512-byte block. A name of PATH_MAX in a PAX record
	// is under 5 KiB of it.
	decodeMemberOverhead = 16 << 10
	// decodeArchiveOverhead is the archive's: the end-of-archive blocks, the
	// headers of members the entry doesn't count (a file left out of the
	// chunk after it was written whole, #1766), and room to spare. A chunk
	// with an archive padding member records no writer, so it isn't bounded
	// (the #2716 review, round 3). It is frameDecodeFloor, the least a frame's decode is
	// bounded at (#1430).
	decodeArchiveOverhead = frameDecodeFloor
)

// errChunkDecodeBound is the error of a chunk whose tar stream decodes to
// more than chunkDecodeBound allows (#2701).
var errChunkDecodeBound = errors.New("the chunk decodes to more than its manifest entry allows")

// chunkFiles is what a manifest's file entries record a chunk holds: the
// entries that name it, and the bytes of the members they record (#2701
// review).
type chunkFiles struct {
	n     int
	bytes int64 // -1 once the sum is more than any chunk holds
}

// add counts f, an entry that names the chunk.
func (t *chunkFiles) add(f *FileEntry) {
	t.n++
	n := max(recordedMemberSize(f), 0)
	if t.bytes < 0 || n > math.MaxInt64/4-t.bytes {
		t.bytes = -1
		return
	}
	t.bytes += n
}

// chunkBound is chunkDecodeBound's bound on a chunk's decode, and the files
// and bytes it took it from, which its error names.
type chunkBound struct {
	bound int64 // 0: none
	files int
	size  int64
}

// chunkDecodeBound returns the most bytes the tar stream of chunk c may decode
// to (#2701), given t, what the manifest's file entries record it holds, or
// a bound of 0 when c's entry records nothing to bound it by.
//
// A restore or a deep verify decodes a chunk's whole stream, the members no
// file asks for included, and only then is the chunk's checksum known. A
// chunk replaced by one of zstd blocks that each decode to 128 KiB of one
// byte, about 32,000:1, decoded to terabytes: memory was bounded (zstdlimit,
// #2303), the time the decode took wasn't. It is now bounded by what the
// manifest records the chunk holds: the more of the entry's UncompressedSize
// and the sum of the member sizes its files' entries record, twice over;
// then decodeMemberOverhead for each file and decodeArchiveOverhead.
//
// #2701 review: the sum, as before #1820 a chunk's UncompressedSize was the
// sizes the scan found, where its files' entries record the sizes they were
// archived at (#910): a log scanned at 1 MiB and archived at 50 MiB, as it
// grew in between, is a 50 MiB member of a chunk whose entry records 1 MiB.
// Twice that leaves room for a file that grew so before #910 recorded it.
//
// An entry that records no UncompressedSize, as a legacy one may, gives no
// bound, and neither does a chunk no entry counts a file in, or one whose
// sizes no chunk could have.
//
// The #2716 review, round 2: nor does one that records no writer
// (ChunkEntry.WrittenBy), as no chunk an upload before v0.55.0 wrote does.
// Before #910 (v0.42.0), a file that grew after the scan was stored at the
// size it was read at when the archiver read files in parallel, while its
// entry and the chunk's recorded the scan's: past any bound they give. Restore
// refuses that member, as before (checkMemberSize), but passed over it to
// restore the chunk's other files, which a bound refused with it. No manifest
// records which release wrote a chunk before WrittenBy, and its format
// Version doesn't say: a compaction records its own over its chunks'.
//
// Round 3: nor does a chunk holding an archive padding member, whose upload
// records no writer (pipeline Job.chunkWriter). The padding follows the
// files, up to MaxPaddingRatio of the archive, and UncompressedSize doesn't
// count it, so a ratio over about a half was past the bound.
func chunkDecodeBound(c *ChunkEntry, t chunkFiles) chunkBound {
	if c == nil || c.WrittenBy == "" || c.UncompressedSize <= 0 || t.bytes < 0 {
		return chunkBound{}
	}
	size := max(c.UncompressedSize, t.bytes)
	members := max(c.FileCount, len(c.FilePaths), t.n)
	if members <= 0 || size > math.MaxInt64/4 || int64(members) > math.MaxInt64/4/decodeMemberOverhead {
		return chunkBound{}
	}
	return chunkBound{bound: 2*size + int64(members)*decodeMemberOverhead + decodeArchiveOverhead, files: members, size: size}
}

// looser reports whether b bounds a decode less than o: not at all, where o
// does, or at more bytes.
func (b chunkBound) looser(o chunkBound) bool {
	return o.bound != 0 && (b.bound == 0 || b.bound > o.bound)
}

// chunkBounds is chunkDecodeBound of each chunk of a manifest, by its key,
// built on first use (of).
type chunkBounds struct {
	once  sync.Once
	byKey map[string]chunkBound
}

// of returns the bound on the decode of m's chunk whose S3Key is key, which
// is none for a key m records no chunk at. Of two entries with one key, the
// one that bounds the decode least counts.
func (b *chunkBounds) of(m *Manifest, key string) chunkBound {
	b.once.Do(func() {
		files := make(map[string]chunkFiles, len(m.Chunks))
		for i := range m.Files {
			if f := &m.Files[i]; f.S3Key != "" {
				t := files[f.S3Key]
				t.add(f)
				files[f.S3Key] = t
			}
		}
		b.byKey = make(map[string]chunkBound, len(m.Chunks))
		for i := range m.Chunks {
			c := &m.Chunks[i]
			cb := chunkDecodeBound(c, files[c.S3Key])
			if prev, ok := b.byKey[c.S3Key]; !ok || cb.looser(prev) {
				b.byKey[c.S3Key] = cb
			}
		}
	})
	return b.byKey[key]
}

// decodeBounded returns r, the decoded tar stream of the chunk at key,
// reading which fails with an integrityError wrapping errChunkDecodeBound
// once more than cb's bound of it is read, and keeps failing. With no bound
// it returns r.
func decodeBounded(r io.Reader, cb chunkBound) io.Reader {
	if cb.bound == 0 {
		return r
	}
	return &boundedDecode{r: r, cb: cb}
}

// boundedDecode is decodeBounded's reader.
type boundedDecode struct {
	r  io.Reader
	n  int64 // bytes read so far
	cb chunkBound
}

// Read implements io.Reader. It reads at most one byte past the bound, so a
// stream that ends at the bound is within it, and it hands on no byte past
// the bound.
func (b *boundedDecode) Read(p []byte) (int, error) {
	if b.n > b.cb.bound {
		return 0, b.exceeded()
	}
	if room := b.cb.bound + 1 - b.n; int64(len(p)) > room {
		p = p[:room]
	}
	n, err := b.r.Read(p)
	b.n += int64(n)
	if b.n > b.cb.bound {
		return n - int(b.n-b.cb.bound), b.exceeded() // the bytes up to the bound
	}
	return n, err
}

// exceeded is the error of a stream past the bound: an integrityError, as the
// chunk's bytes don't match what its entry records.
func (b *boundedDecode) exceeded() error {
	return &integrityError{fmt.Errorf("%w: it decodes to more than %d bytes, the most its entry allows for %d file(s) "+
		"of %d bytes, so it isn't the chunk the manifest records (#2701)", errChunkDecodeBound, b.cb.bound,
		b.cb.files, b.cb.size)}
}
