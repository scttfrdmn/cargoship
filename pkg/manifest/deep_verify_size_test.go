package manifest

import (
	"bytes"
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestVerifyFiles_ComparesMemberSize is the #1040 regression. The chunked deep
// verify never compared a tar member's size with the size the manifest records,
// so an archive written before #910 (the scan's size recorded, a different size
// archived) passed verify --deep while restore refused it.
func TestVerifyFiles_ComparesMemberSize(t *testing.T) {
	a := bytes.Repeat([]byte("cargoship-1040-a "), 120) // 2040 bytes
	b := bytes.Repeat([]byte("cargoship-1040-b "), 30)
	key := "backups/uploads/20261130-size/shard-0/chunk-0.tar.zst"

	cases := []struct {
		name     string
		member   string             // a.txt's tar name; "" is data/a.txt
		edit     func(f *FileEntry) // applied to a.txt's entry
		pass     bool
		inDetail string
	}{
		{name: "sizes agree", edit: func(*FileEntry) {}, pass: true},
		{
			name: "manifest records more than the member holds (#910 shrink)",
			edit: func(f *FileEntry) { f.Size = 3000 }, inDetail: "the archive holds 2040 bytes but the manifest records 3000",
		},
		{
			name: "manifest records less than the member holds (#910 growth)",
			edit: func(f *FileEntry) { f.Size = 1000 }, inDetail: "the archive holds 2040 bytes but the manifest records 1000",
		},
		{
			name:     "a matching per-file checksum does not excuse a size disagreement",
			edit:     func(f *FileEntry) { f.Size, f.Checksum = 3000, sha256hex(a) },
			inDetail: "the archive holds 2040 bytes but the manifest records 3000",
		},
		{
			name: "a split part is sized by its Length", member: "data/a.txt.part1",
			edit: func(f *FileEntry) {
				f.Path, f.PartIndex, f.TotalParts = "data/a.txt", 1, 2
				f.Size, f.Offset, f.Length = 9000, 4000, int64(len(a))
			},
			pass: true,
		},
		{
			name: "a split part whose member disagrees with its Length", member: "data/a.txt.part1",
			edit: func(f *FileEntry) {
				f.Path, f.PartIndex, f.TotalParts = "data/a.txt", 1, 2
				f.Size, f.Offset, f.Length = 9000, 4000, 2500
			},
			inDetail: "the archive holds 2040 bytes but the manifest records 2500",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			member := tc.member
			if member == "" {
				member = "data/a.txt"
			}
			files := []framedFile{{member, a}, {"data/b.txt", b}}
			chunk, frames, offsets := buildStdlibFramedChunk(t, files, 1<<20)
			m := framedManifest(key, files, frames, offsets)
			m.ChecksumAlgorithm = ChecksumAlgorithmSHA256
			tc.edit(&m.Files[0])

			dl := &fakeDownloader{objects: map[string][]byte{key: chunk}}
			res, err := NewDeepVerifier(m, dl).VerifyFiles(context.Background())
			require.NoError(t, err)
			require.Len(t, res.Files, 2)
			if tc.pass {
				assert.True(t, res.Passed(), "%+v", res)
				return
			}
			assert.False(t, res.Passed(), "a size disagreement must fail verify --deep: %+v", res)
			assert.Equal(t, 1, res.Mismatched)
			assert.Equal(t, 1, res.CoveredByChunk, "b.txt is unaffected")
			var fr FileVerifyResult
			for _, f := range res.Files {
				if f.Path == "data/a.txt" {
					fr = f
				}
			}
			assert.Equal(t, ChunkVerifyMismatch, fr.Status)
			assert.Contains(t, fr.Detail, tc.inDetail)
		})
	}
}
