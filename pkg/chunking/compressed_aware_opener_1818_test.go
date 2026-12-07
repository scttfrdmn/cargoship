package chunking

import (
	"bytes"
	"errors"
	"io"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestCompressedAwareChunker_SetOpener pins #1818 review round 1 (N2): with an
// opener set, each file's sample is read through it, with the file the scan
// sent (its metadata too), and a file it refuses is estimated at its raw
// size. The estimator opened each path by name, which follows a link and
// blocks on a FIFO.
func TestCompressedAwareChunker_SetOpener(t *testing.T) {
	dir := t.TempDir()
	// No extensions, so no ratio is cached and each file is sampled. None
	// exists, so a read by path would fail and give the raw size.
	zeros := File{Path: filepath.Join(dir, "zeros"), Size: 64 << 10, Metadata: map[string]string{"id": "scanned"}}
	refused := File{Path: filepath.Join(dir, "refused"), Size: 64 << 10}
	empty := File{Path: filepath.Join(dir, "empty")}
	var opened []string
	chunker, err := NewCompressedAwareChunker()
	require.NoError(t, err)
	chunker.SetOpener(func(f File) (io.ReadCloser, error) {
		opened = append(opened, filepath.Base(f.Path))
		if f.Path == refused.Path {
			return nil, errors.New("refusing to read it")
		}
		assert.Equal(t, "scanned", f.Metadata["id"], "the opener is given the file the scan sent")
		return io.NopCloser(bytes.NewReader(make([]byte, zeros.Size))), nil
	})

	got, err := chunker.CreateChunksWithMetadata([]File{zeros})
	require.NoError(t, err)
	assert.Less(t, got.TotalEstimatedCompressedSize, zeros.Size/10, "the sample is the opener's: zeros compress")

	got, err = chunker.CreateChunksWithMetadata([]File{refused})
	require.NoError(t, err)
	assert.Equal(t, refused.Size, got.TotalEstimatedCompressedSize, "a file the opener refuses is estimated at its raw size")

	got, err = chunker.CreateChunksWithMetadata([]File{empty})
	require.NoError(t, err)
	assert.Zero(t, got.TotalEstimatedCompressedSize)
	assert.Equal(t, []string{"zeros", "refused"}, opened, "an empty file isn't opened")

	opened = nil
	chunks, err := chunker.CreateChunks([]File{zeros, refused})
	require.NoError(t, err)
	assert.NotEmpty(t, chunks)
	assert.Equal(t, []string{"zeros", "refused"}, opened, "CreateChunks reads through the opener too")
}
