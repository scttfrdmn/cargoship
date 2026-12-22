package pipeline

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/scttfrdmn/cargoship/internal/version"
)

// TestJob_ChunkWriterIsntSetForAPaddedChunk pins what a chunk's entry
// records as its writer (ChunkEntry.WrittenBy): this release, so a restore
// and a verify --deep bound its decode (#2701), unless the archiver wrote an
// archive padding member to it, which the entry's UncompressedSize doesn't
// count (the #2716 review, round 3). Such a chunk records none, and isn't
// bounded, as no chunk an earlier release wrote is.
func TestJob_ChunkWriterIsntSetForAPaddedChunk(t *testing.T) {
	j := &Job{}
	assert.Equal(t, version.Version, j.chunkWriter())
	assert.NotEmpty(t, j.chunkWriter())
	j.setPadded()
	assert.Empty(t, j.chunkWriter(), "a padded chunk records no writer")
}
