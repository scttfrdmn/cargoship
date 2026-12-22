package manifest

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
)

// ProveChunkObject reads r, the bytes of an object, to its end, and reports
// whether they are the bytes chunk c records, by a digest c records that
// covers all of them, as deep verify proves a chunk (chunkProofFor): its
// whole-object checksum (ChunkEntry.Checksum, the SHA-256 of the compressed
// archive), or a checksum of each frame of a frame index that tiles them
// (FrameEntry.Checksum). algorithm is the manifest's ChecksumAlgorithm.
// recorded is false, and nothing is read, when c records no such digest or
// algorithm isn't SHA-256 (CSH-SEC-005): nothing c records then shows whose
// the bytes are. err is r failing.
//
// A digest is evidence only one who has read the bytes can give: one who may
// store objects but not read them can't record the digest of another's
// (#2713 review).
func ProveChunkObject(r io.Reader, c *ChunkEntry, algorithm string) (proven, recorded bool, err error) {
	p := chunkProofFor(c, algorithm == ChecksumAlgorithmSHA256)
	if !p.canProve() {
		return false, false, nil
	}
	if _, err := io.Copy(p, r); err != nil {
		return false, true, err
	}
	return p.proven(), true, nil
}

// ProveFileObject is ProveChunkObject for f, a direct upload's file, whose
// object holds its bytes as they were sent: by its checksum, the SHA-256 of
// those bytes (DirectFileRecord.Checksum). recorded is false, and nothing is
// read, when f records none, as with --no-file-checksums, or algorithm isn't
// SHA-256.
func ProveFileObject(r io.Reader, f *FileEntry, algorithm string) (proven, recorded bool, err error) {
	if f.Checksum == "" || algorithm != ChecksumAlgorithmSHA256 {
		return false, false, nil
	}
	h := sha256.New()
	if _, err := io.Copy(h, r); err != nil {
		return false, true, err
	}
	return hex.EncodeToString(h.Sum(nil)) == f.Checksum, true, nil
}
