package manifest

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestProveObject pins the #2713 review's evidence: an object is proven
// another upload's only by a digest its manifest records that covers all of
// it. One that records none, or under an algorithm that can't be recomputed,
// proves nothing and reads nothing.
func TestProveObject(t *testing.T) {
	data := []byte("cargoship-test 2713 object")
	sum := sha256.Sum256(data)
	digest := hex.EncodeToString(sum[:])
	other := sha256.Sum256([]byte("other bytes"))
	failing := iotestErrReader{}
	for _, tc := range []struct {
		name               string
		chunk              *ChunkEntry
		file               *FileEntry
		algorithm          string
		r                  io.Reader
		proven, recorded   bool
		wantErr, untouched bool
	}{
		{name: "a chunk at its checksum", chunk: &ChunkEntry{Checksum: digest}, algorithm: ChecksumAlgorithmSHA256,
			r: bytes.NewReader(data), proven: true, recorded: true},
		{name: "a chunk at another checksum", chunk: &ChunkEntry{Checksum: hex.EncodeToString(other[:])},
			algorithm: ChecksumAlgorithmSHA256, r: bytes.NewReader(data), recorded: true},
		{name: "a chunk with no checksum", chunk: &ChunkEntry{}, algorithm: ChecksumAlgorithmSHA256, untouched: true},
		{name: "a chunk with a frame that records no checksum", chunk: &ChunkEntry{Frames: []FrameEntry{{CompressedSize: 1}}},
			algorithm: ChecksumAlgorithmSHA256, untouched: true},
		{name: "a chunk under an algorithm that can't be recomputed", chunk: &ChunkEntry{Checksum: digest}, algorithm: "md5",
			untouched: true},
		{name: "a chunk under no algorithm", chunk: &ChunkEntry{Checksum: digest}, untouched: true},
		{name: "a chunk that can't be read", chunk: &ChunkEntry{Checksum: digest}, algorithm: ChecksumAlgorithmSHA256,
			r: failing, recorded: true, wantErr: true},
		{name: "a file at its checksum", file: &FileEntry{Checksum: digest}, algorithm: ChecksumAlgorithmSHA256,
			r: bytes.NewReader(data), proven: true, recorded: true},
		{name: "a file at another checksum", file: &FileEntry{Checksum: hex.EncodeToString(other[:])},
			algorithm: ChecksumAlgorithmSHA256, r: bytes.NewReader(data), recorded: true},
		{name: "a file with no checksum", file: &FileEntry{}, algorithm: ChecksumAlgorithmSHA256, untouched: true},
		{name: "a file under an algorithm that can't be recomputed", file: &FileEntry{Checksum: digest}, algorithm: "md5",
			untouched: true},
		{name: "a file that can't be read", file: &FileEntry{Checksum: digest}, algorithm: ChecksumAlgorithmSHA256,
			r: failing, recorded: true, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := tc.r
			if tc.untouched {
				r = iotestPanicReader{t}
			}
			var proven, recorded bool
			var err error
			if tc.chunk != nil {
				proven, recorded, err = ProveChunkObject(r, tc.chunk, tc.algorithm)
			} else {
				proven, recorded, err = ProveFileObject(r, tc.file, tc.algorithm)
			}
			assert.Equal(t, tc.proven, proven, "proven")
			assert.Equal(t, tc.recorded, recorded, "recorded")
			assert.Equal(t, tc.wantErr, err != nil, "%v", err)
		})
	}
}

// iotestErrReader fails every read.
type iotestErrReader struct{}

func (iotestErrReader) Read([]byte) (int, error) { return 0, errors.New("read failed") }

// iotestPanicReader fails the test it is read in.
type iotestPanicReader struct{ t *testing.T }

func (r iotestPanicReader) Read([]byte) (int, error) {
	r.t.Error("read, with no digest to prove it by")
	return 0, io.EOF
}
