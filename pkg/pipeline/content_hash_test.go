package pipeline

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/chunking"
)

func md5Hex(b []byte) string {
	s := md5.Sum(b) //nolint:gosec // DVC's content hash, not a security use
	return hex.EncodeToString(s[:])
}

// archiveForHashes archives files through the per-chunk writer, framed or not,
// with per-file checksums on or off, and returns the job it recorded on.
func archiveForHashes(t *testing.T, dir string, files []chunking.File, checksums, framed bool) *Job {
	t.Helper()
	stage, err := NewArchiverStage(&ArchiverConfig{Workers: 1, SourcePath: dir, FileChecksums: checksums},
		make(chan *Job), make(chan *Job))
	require.NoError(t, err)
	defer func() { _ = stage.Stop() }()

	var buf bytes.Buffer
	var fr *framer
	if framed {
		fr = newTestFramer(t, &buf, 16*1024) // small, so a file spans frames
	} else {
		cwU := &countingWriter{w: &buf}
		fr = &framer{tw: tar.NewWriter(cwU), cwU: cwU}
	}
	job := &Job{Chunk: chunking.Chunk{Files: files}, Metadata: map[string]string{}}
	var total int64
	require.NoError(t, stage.addFilesWithParallelIO(context.Background(), fr.tw, fr, job, files, &total))
	require.NoError(t, fr.tw.Close())
	return job
}

// TestArchive_RecordsContentHash pins #987 on both archiver paths (fewer than 3
// files streams each; 3+ reads them in parallel), framed and plain: each whole
// file's MD5 is taken alongside its SHA-256, and only when per-file checksums
// are on.
func TestArchive_RecordsContentHash(t *testing.T) {
	for _, n := range []int{2, 4} {
		for _, framed := range []bool{false, true} {
			t.Run(fmt.Sprintf("files=%d/framed=%v", n, framed), func(t *testing.T) {
				dir := t.TempDir()
				var files []chunking.File
				want := map[string]string{}
				for i := 0; i < n; i++ {
					p := filepath.Join(dir, fmt.Sprintf("f%d.dat", i))
					data := append([]byte(fmt.Sprintf("cargoship-md5-%d-", i)), bytes.Repeat([]byte{byte(i)}, 40000)...)
					require.NoError(t, os.WriteFile(p, data, 0o600))
					files = append(files, chunking.File{Path: p, Size: int64(len(data))})
					want[p] = md5Hex(data)
				}

				job := archiveForHashes(t, dir, files, true, framed)
				assert.Equal(t, want, job.FileContentHashes(), "every whole file's MD5 is recorded")
				assert.Len(t, job.FileChecksums(), n, "the SHA-256s are still recorded")

				off := archiveForHashes(t, dir, files, false, framed)
				assert.Nil(t, off.FileContentHashes(), "--no-file-checksums takes no MD5 either")
			})
		}
	}
}

// TestArchive_SplitPartHasNoContentHash: a split part gets its SHA-256 but no
// MD5, since DVC's MD5 is of the whole file and the parts are archived apart.
func TestArchive_SplitPartHasNoContentHash(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "big.dat")
	data := append([]byte("cargoship-md5-split-"), bytes.Repeat([]byte("x"), 1000)...)
	require.NoError(t, os.WriteFile(p, data, 0o600))
	part := chunking.File{Path: p, Size: int64(len(data)), Length: 500, TotalParts: 2}

	for _, n := range []int{1, 3} { // streaming and parallel paths
		files := make([]chunking.File, n)
		for i := range files {
			files[i] = part
		}
		job := archiveForHashes(t, dir, files, true, false)
		assert.Contains(t, job.FileChecksums(), p+"#0", "the part's SHA-256 is recorded")
		assert.Nil(t, job.FileContentHashes(), "a split part has no MD5")
	}
}

// TestSentBytesHasher_ContentHash: the direct uploader's hasher takes the MD5 in
// the same pass as the SHA-256, restarting both on a rewind.
func TestSentBytesHasher_ContentHash(t *testing.T) {
	data := []byte("cargoship-test sent bytes md5")
	h := &sentBytesHasher{r: bytes.NewReader(data), h: sha256.New(), md5: md5.New()} //nolint:gosec // test
	buf := make([]byte, 7)
	_, err := h.Read(buf) // a signing pass, cut short
	require.NoError(t, err)
	_, err = h.Seek(0, 0)
	require.NoError(t, err)
	for {
		if _, err := h.Read(buf); err != nil {
			break
		}
	}
	_, ok := h.sum(int64(len(data)))
	require.True(t, ok)
	assert.Equal(t, md5Hex(data), h.contentHash())

	assert.Empty(t, (&sentBytesHasher{}).contentHash(), "no MD5 hasher, no content hash")
}
