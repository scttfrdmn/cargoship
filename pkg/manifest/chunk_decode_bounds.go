package manifest

import "io"

// ErrChunkDecodeBound is wrapped by the error of reading a chunk whose tar
// stream decodes to more than its manifest entry allows (#2701), from a
// reader a ChunkDecodeBound returned: the chunk isn't the one the manifest
// records.
var ErrChunkDecodeBound = errChunkDecodeBound

// ChunkDecodeBounds bounds the decode of a manifest's chunks by what it
// records they hold, as restore and verify --deep bound theirs (#2701), for a
// reader of chunks outside this package, a balance's (#2725). It is safe for
// concurrent use.
type ChunkDecodeBounds struct {
	m *Manifest
	b chunkBounds
}

// NewChunkDecodeBounds returns the bounds on the decodes of m's chunks, which
// it reads on first use.
func NewChunkDecodeBounds(m *Manifest) *ChunkDecodeBounds {
	return &ChunkDecodeBounds{m: m}
}

// Of returns the bound on the decode of the chunk m records at key, its
// S3Key as recorded, not as resolved under the prefix. A key m records no
// chunk at, or a chunk whose entry gives no bound (chunkDecodeBound), has
// none.
func (c *ChunkDecodeBounds) Of(key string) ChunkDecodeBound {
	return ChunkDecodeBound{cb: c.b.of(c.m, key)}
}

// ChunkDecodeBound is the bound on the decode of one chunk. The zero value
// bounds nothing.
type ChunkDecodeBound struct {
	cb chunkBound
}

// Reader returns r, the chunk's decoded tar stream, reading which fails with
// an error wrapping ErrChunkDecodeBound once more than the bound is read,
// and keeps failing. With no bound it returns r.
func (b ChunkDecodeBound) Reader(r io.Reader) io.Reader {
	return decodeBounded(r, b.cb)
}
