package manifest

import (
	"errors"
	"fmt"
	"io"
	"math"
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
	// chunk after it was written whole, #1766, or an archive padding member),
	// and room to spare. It is frameDecodeFloor, the least a frame's decode is
	// bounded at (#1430).
	decodeArchiveOverhead = frameDecodeFloor
)

// errChunkDecodeBound is the error of a chunk whose tar stream decodes to
// more than chunkDecodeBound allows (#2701).
var errChunkDecodeBound = errors.New("the chunk decodes to more than its manifest entry allows")

// chunkDecodeBound returns the most bytes the tar stream of chunk c may decode
// to (#2701), or 0 when its entry records nothing to bound it by.
//
// A restore or a deep verify decodes a chunk's whole stream, the members no
// file asks for included, and only then is the chunk's checksum known. A
// chunk replaced by one of zstd blocks that each decode to 128 KiB of one
// byte, about 32,000:1, decoded to terabytes: memory was bounded (zstdlimit,
// #2303), the time the decode took wasn't. It is now bounded by what the entry
// records the chunk holds: twice its UncompressedSize, the file bytes
// archived, which leaves room for a chunk a release before #1820 archived
// while its files grew (the entry recorded the sizes the scan found), and for
// archive padding, at most a third of the files' bytes; then
// decodeMemberOverhead for each file and decodeArchiveOverhead.
//
// An entry that records no UncompressedSize or no file, as a legacy one may,
// gives no bound, and neither does one whose sizes no chunk could have.
func chunkDecodeBound(c *ChunkEntry) int64 {
	if c == nil || c.UncompressedSize <= 0 {
		return 0
	}
	members := int64(max(c.FileCount, len(c.FilePaths)))
	if members <= 0 {
		return 0
	}
	if c.UncompressedSize > math.MaxInt64/4 || members > math.MaxInt64/4/decodeMemberOverhead {
		return 0
	}
	return 2*c.UncompressedSize + members*decodeMemberOverhead + decodeArchiveOverhead
}

// decodeBounded returns r, the decoded tar stream of chunk c, reading which
// fails with an integrityError wrapping errChunkDecodeBound once more than
// chunkDecodeBound(c) bytes of it are read, and keeps failing. With no bound
// it returns r.
func decodeBounded(r io.Reader, c *ChunkEntry) io.Reader {
	bound := chunkDecodeBound(c)
	if bound == 0 {
		return r
	}
	return &boundedDecode{r: r, bound: bound, chunk: c}
}

// boundedDecode is decodeBounded's reader.
type boundedDecode struct {
	r     io.Reader
	n     int64 // bytes read so far
	bound int64
	chunk *ChunkEntry
}

// Read implements io.Reader. It reads at most one byte past the bound, so a
// stream that ends at the bound is within it, and it hands on no byte past
// the bound.
func (b *boundedDecode) Read(p []byte) (int, error) {
	if b.n > b.bound {
		return 0, b.exceeded()
	}
	if room := b.bound + 1 - b.n; int64(len(p)) > room {
		p = p[:room]
	}
	n, err := b.r.Read(p)
	b.n += int64(n)
	if b.n > b.bound {
		return n - int(b.n-b.bound), b.exceeded() // the bytes up to the bound
	}
	return n, err
}

// exceeded is the error of a stream past the bound: an integrityError, as the
// chunk's bytes don't match what its entry records.
func (b *boundedDecode) exceeded() error {
	c := b.chunk
	return &integrityError{fmt.Errorf("%w: it decodes to more than %d bytes, the most its entry allows for %d file(s) "+
		"of %d bytes, so it isn't the chunk the manifest records (#2701)", errChunkDecodeBound, b.bound,
		max(c.FileCount, len(c.FilePaths)), c.UncompressedSize)}
}

// chunkAt returns the manifest's chunk whose S3Key is s3Key, or nil. Of two
// entries with one key, it returns the one whose decode chunkDecodeBound
// bounds least.
func (se *SelectiveExtractor) chunkAt(s3Key string) *ChunkEntry {
	se.chunksMu.Lock()
	defer se.chunksMu.Unlock()
	if se.chunks == nil {
		se.chunks = make(map[string]*ChunkEntry, len(se.manifest.Chunks))
		for i := range se.manifest.Chunks {
			c := &se.manifest.Chunks[i]
			if prev := se.chunks[c.S3Key]; prev == nil || boundsLess(c, prev) {
				se.chunks[c.S3Key] = c
			}
		}
	}
	return se.chunks[s3Key]
}

// boundsLess reports whether chunkDecodeBound bounds a's decode less than b's:
// not at all, where b's is bounded, or at more bytes.
func boundsLess(a, b *ChunkEntry) bool {
	ab, bb := chunkDecodeBound(a), chunkDecodeBound(b)
	return bb != 0 && (ab == 0 || ab > bb)
}
