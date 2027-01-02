package manifest

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestVerifyFiles_ABoundFileIsCheckedByItsSHA256WhateverTheViewRecords pins
// the #2775 review, round 6, 2. A file bound to its key by the SHA-256 the
// version that recorded it records, a merged file of a compacted version
// (FileEntry.ancestorKey) or a duplicate read in its upload's root
// (FileEntry.dupKey), is checked against that SHA-256 by restore whatever
// algorithm the merged view records, the newest version's (digestMismatch,
// round 5). verify --deep took the view's algorithm for it, so it called
// such a file Unverifiable under another algorithm, or none, where restore
// checks it and takes it. It checks it too now: its own bytes are OK, and
// other bytes of its size a mismatch. A file nothing binds stays
// Unverifiable under an algorithm verify can't recompute.
func TestVerifyFiles_ABoundFileIsCheckedByItsSHA256WhateverTheViewRecords(t *testing.T) {
	body := []byte("cargoship-test 2775 a merged file")
	sum := sha256.Sum256(body)
	const key = "x/y/uploads/u1/files/a.txt"
	for _, tc := range []struct {
		name, algo string
		ancestor   bool
		other      bool
		want       ChunkVerifyStatus
	}{
		{name: "bound, another algorithm", algo: "md5", ancestor: true, want: ChunkVerifyOK},
		{name: "bound, no algorithm", algo: "", ancestor: true, want: ChunkVerifyOK},
		{name: "bound, another algorithm, other bytes", algo: "md5", ancestor: true, other: true, want: ChunkVerifyMismatch},
		{name: "bound, sha256", algo: ChecksumAlgorithmSHA256, ancestor: true, want: ChunkVerifyOK},
		{name: "unbound, another algorithm", algo: "md5", want: ChunkVerifyUnverifiable},
		{name: "unbound, no algorithm", algo: "", want: ChunkVerifyUnverifiable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stored := body
			if tc.other {
				stored = []byte("cargoship-test 2775 other bytes!!")
				require.Len(t, stored, len(body))
			}
			m := &Manifest{Version: "2.4", UploadID: "u3", DatasetID: "u1", Prefix: "x//y", Bucket: "b",
				ChecksumAlgorithm: tc.algo, Files: []FileEntry{{Path: "/src/a.txt", S3Key: key, Size: int64(len(body)),
					Checksum: hex.EncodeToString(sum[:]), ancestorKey: tc.ancestor, ObjectETag: "e", Mode: new(uint32(0o644))}}}
			client := &mockS3Client{chunks: map[string][]byte{key: stored, "x//y/" + key: stored}}
			res, err := NewDeepVerifier(m, client).VerifyFiles(context.Background())
			require.NoError(t, err)
			require.Len(t, res.Files, 1)
			assert.Equal(t, tc.want, res.Files[0].Status, "%+v", res.Files[0])
		})
	}
}
