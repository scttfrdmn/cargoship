package manifest

import (
	"archive/tar"
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestBatchRestore_ADuplicateRefusedForItsPathFailsAlone pins the #3179
// review, round 2, B. A duplicate refused for what is at its path, as it is
// written, stopped the walk, and every file after it failed with it: a
// directory at its path (copyContained's check, or, with --overwrite, the
// rename of the member spooled for it, which then removed the spooled
// member), or a file where a directory of its path goes (prepareRestore).
// Only that duplicate fails now, and a directory at its path is refused as
// that before the spooled member is renamed, whatever the policy for an
// existing file. The next duplicate is still written from the spooled
// member, and the chunk's later file is restored.
func TestBatchRestore_ADuplicateRefusedForItsPathFailsAlone(t *testing.T) {
	const dup2 = "e/dup2.bin" // a second duplicate of the original's content
	spooled := []string{dedupOther, dedupDup, dup2}
	isDir := "refusing to restore " + dedupDup + ": destination path is a directory"
	for _, tc := range []struct {
		name     string
		targets  []string
		at       string // what is made at dest, relative
		file     bool   // a file, not a directory
		existing ExistingFilePolicy
		refusal  string
	}{
		{"a directory at the path, the member spooled", spooled, dedupDup, false, ExistingRefuse, isDir},
		{"a directory at the path, the member spooled, --overwrite", spooled, dedupDup, false, ExistingOverwrite, isDir},
		{"a directory at the path, copied from the original", []string{dedupOrig, dedupOther, dedupDup, dup2},
			dedupDup, false, ExistingRefuse, isDir},
		{"a file where a directory of the path goes", spooled, "b", true, ExistingRefuse,
			"refusing to restore under b: path component is not a directory"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fx := newDedupFixture(t, false)
			second := fx.m.Files[len(fx.m.Files)-1]
			second.Path = dup2
			fx.m.Files = append(fx.m.Files, second)
			fx.m.TotalFiles = int64(len(fx.m.Files))
			dest := t.TempDir()
			dl := &obstructingDownloader{d: &rangeDownloader{object: fx.object, honorRange: true},
				at: filepath.Join(dest, filepath.FromSlash(tc.at)), file: tc.file}
			stats, err := NewSelectiveExtractor(fx.m, dl, 0).SetVerify(true).SetExisting(tc.existing).
				BatchRestore(restoreCtx(t), tc.targets, dest)
			require.NoError(t, err)
			assert.Equal(t, int64(len(tc.targets)-1), stats.Restored, "all but the duplicate: %v", stats.Errors)
			assert.Equal(t, int64(1), stats.Failed, "%v", stats.Errors)
			require.Len(t, stats.Errors, 1, "%v", stats.Errors)
			assert.Contains(t, stats.Errors[0], tc.refusal)
			got, err := os.ReadFile(filepath.Join(dest, filepath.FromSlash(dup2)))
			require.NoError(t, err, "the next duplicate is written")
			assert.Equal(t, fx.shared, got, "the next duplicate holds the original's bytes")
			_, err = os.Stat(filepath.Join(dest, filepath.FromSlash(dedupOther)))
			assert.NoError(t, err, "the chunk's later file is restored")
			for _, dir := range []string{dest, filepath.Join(dest, "c"), filepath.Join(dest, "e")} {
				noTempFiles(t, dir)
			}
		})
	}
}

// TestBatchRestore_AWalkTakesAtMostFourErrorEntries pins the #3179 review,
// round 2, C. Each file a walk failed alone took an entry of
// RestoreStats.Errors: here 30 files whose members don't match their
// checksums. So one walk filled the entries' cap (maxRecordedErrors), and
// the failure of another chunk, whose GET fails, wasn't recorded. A walk
// records three of its own now, and one more that counts the rest and names
// a few, with the first's cause. Failed still counts every file.
func TestBatchRestore_AWalkTakesAtMostFourErrorEntries(t *testing.T) {
	const walked, gone = "chunk-0.tar.zst", "chunk-1.tar.zst"
	const mismatched = 30
	m := &Manifest{Version: ManifestVersion, UploadID: "20261231-3179", Bucket: "test-bucket", Prefix: "backups",
		Region: "us-east-1", CompressionType: "zstd", ChecksumAlgorithm: ChecksumAlgorithmSHA256}
	var targets []string
	add := func(id int, key string, f framedFile) {
		if id == len(m.Chunks) {
			m.Chunks = append(m.Chunks, ChunkEntry{ID: id, S3Key: key, CreatedAt: time.Now(), UploadedAt: time.Now()})
		}
		m.Chunks[id].FileCount++
		m.Chunks[id].FilePaths = append(m.Chunks[id].FilePaths, f.name)
		m.Files = append(m.Files, FileEntry{Path: f.name, Size: int64(len(f.content)), ModTime: time.Now(), ChunkID: id,
			S3Key: key, Checksum: checksumOf([]byte("cargoship-test 3179: not this file's bytes")), ObjectETag: "e", Mode: new(uint32(0o644))})
		targets = append(targets, f.name)
	}

	var raw bytes.Buffer
	tw := tar.NewWriter(&raw)
	for i := range mismatched {
		f := framedFile{fmt.Sprintf("w/f%02d.txt", i), []byte(fmt.Sprintf("cargoship-test 3179 mismatched %02d", i))}
		tarMember(t, tw, f)
		add(0, walked, f)
	}
	require.NoError(t, tw.Close())
	add(1, gone, framedFile{"g/f00.txt", []byte("cargoship-test 3179 a file of the chunk that is gone")})
	m.TotalFiles, m.TotalChunks = int64(len(m.Files)), len(m.Chunks)

	dl := &fakeDownloader{objects: map[string][]byte{m.Prefix + "/" + walked: zstdOf(t, raw.Bytes())}}
	stats, err := NewSelectiveExtractor(m, dl, 0).SetVerify(true).BatchRestore(restoreCtx(t), targets, t.TempDir())
	require.NoError(t, err)
	assert.Zero(t, stats.Restored, "%v", stats.Errors)
	assert.Equal(t, int64(mismatched+1), stats.Failed, "every file is counted")
	assert.Zero(t, stats.FailedUnnamed(len(stats.Errors)), "each failed file has its reason: %v", stats.Errors)
	require.Len(t, stats.Errors, 5, "the walk's three, its one more, and the GET's: %v", stats.Errors)
	mismatch := func(name string) string {
		return fmt.Sprintf("checksum mismatch for %s in chunk %q: stored data does not match manifest", name, walked)
	}
	for _, f := range []string{"w/f00.txt", "w/f01.txt", "w/f02.txt"} {
		assert.Contains(t, stats.Errors, mismatch(f))
	}
	assert.Contains(t, stats.Errors, fmt.Sprintf("%s: %d more file(s) not restored, among them w/f03.txt, w/f04.txt, "+
		"w/f05.txt (first cause: %s)", walked, mismatched-3, mismatch("w/f03.txt")))
	assert.Contains(t, strings.Join(stats.Errors, "\n"), "NoSuchKey: "+m.Prefix+"/"+gone,
		"the other chunk's failure is recorded too")
}
