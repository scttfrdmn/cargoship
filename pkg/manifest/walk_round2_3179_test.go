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

// TestBatchRestore_AMemberNotAskedForThatDisagreesDoubtsTheWalk pins the
// #3179 review, round 2, A. The walk doubted its stream past a member whose
// header disagreed with the manifest only when that member's file was asked
// for. With only data/c.txt asked for, b, whose header claims none of its
// bytes, was skipped by that header, and the header inside b, for c, of c's
// size and other bytes, was restored as c, which nothing proves. Every
// member the manifest records in the chunk is checked now, asked for or not:
// by its header's size, and by its type, as a header of a type with no data
// is skipped by none of it whatever size it claims.
func TestBatchRestore_AMemberNotAskedForThatDisagreesDoubtsTheWalk(t *testing.T) {
	for _, tc := range []struct {
		name     string
		typeflag byte
		doubt    string
	}{
		{"its size", tar.TypeReg, `data/b.txt's size in chunk "` + walkKey + `" disagreed with the manifest`},
		{"its type", tar.TypeDir, `data/b.txt's header in chunk "` + walkKey + `" isn't a regular file's, as the ` +
			"manifest records it"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			object, m, files := doubtingChunk(t, tc.typeflag)
			c := files[2]
			stats, dest := walkRestore(t, m, object, c.name)
			assert.Zero(t, stats.Restored, "nothing proves the c the walk finds first: %v", stats.Errors)
			assert.Equal(t, int64(1), stats.Failed, "%v", stats.Errors)
			require.Len(t, stats.Errors, 1, "%v", stats.Errors)
			assert.Equal(t, "data/c.txt: not restored: "+tc.doubt+", so what follows can't be trusted", stats.Errors[0])
			assertAbsent(t, dest, c.name)
			noTempFiles(t, dest)
		})
	}
}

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
// RestoreStats.Errors: here b, whose size disagrees with the manifest, and
// the 30 files past it that nothing proves. So one walk filled the entries'
// cap (maxRecordedErrors), and the failure of another chunk, whose GET
// fails, wasn't recorded. A walk records three of its own now, and one more
// that counts the rest and names a few, with the first's cause. Failed still
// counts every file.
func TestBatchRestore_AWalkTakesAtMostFourErrorEntries(t *testing.T) {
	const walked, gone = "chunk-0.tar.zst", "chunk-1.tar.zst"
	const unproved = 30
	m := &Manifest{Version: ManifestVersion, UploadID: "20261231-3179", Bucket: "test-bucket", Prefix: "backups",
		Region: "us-east-1", CompressionType: "zstd", ChecksumAlgorithm: ChecksumAlgorithmSHA256}
	var targets []string
	add := func(id int, key string, f framedFile, size int64) {
		if id == len(m.Chunks) {
			m.Chunks = append(m.Chunks, ChunkEntry{ID: id, S3Key: key, CreatedAt: time.Now(), UploadedAt: time.Now()})
		}
		m.Chunks[id].FileCount++
		m.Chunks[id].FilePaths = append(m.Chunks[id].FilePaths, f.name)
		m.Files = append(m.Files, FileEntry{Path: f.name, Size: size, ModTime: time.Now(), ChunkID: id, S3Key: key})
		targets = append(targets, f.name)
	}

	var raw bytes.Buffer
	tw := tar.NewWriter(&raw)
	b := framedFile{"w/b.txt", []byte("cargoship-test 3179 b, one byte short of what the manifest records")}
	tarMember(t, tw, b)
	add(0, walked, b, int64(len(b.content))+1)
	for i := 1; i <= unproved; i++ {
		f := framedFile{fmt.Sprintf("w/f%02d.txt", i), []byte(fmt.Sprintf("cargoship-test 3179 unproved %02d", i))}
		tarMember(t, tw, f)
		add(0, walked, f, int64(len(f.content)))
	}
	require.NoError(t, tw.Close())
	add(1, gone, framedFile{"g/f00.txt", []byte("cargoship-test 3179 a file of the chunk that is gone")}, 52)
	m.TotalFiles, m.TotalChunks = int64(len(m.Files)), len(m.Chunks)

	dl := &fakeDownloader{objects: map[string][]byte{m.Prefix + "/" + walked: zstdOf(t, raw.Bytes())}}
	stats, err := NewSelectiveExtractor(m, dl, 0).SetVerify(true).BatchRestore(restoreCtx(t), targets, t.TempDir())
	require.NoError(t, err)
	assert.Zero(t, stats.Restored, "%v", stats.Errors)
	assert.Equal(t, int64(1+unproved+1), stats.Failed, "every file is counted")
	assert.Zero(t, stats.FailedUnnamed(len(stats.Errors)), "each failed file has its reason: %v", stats.Errors)
	require.Len(t, stats.Errors, 5, "the walk's three, its one more, and the GET's: %v", stats.Errors)
	joined := strings.Join(stats.Errors, "\n")
	assert.Contains(t, joined, `w/b.txt in chunk "`+walked+`": the archive holds`)
	doubt := `w/b.txt's size in chunk "` + walked + `" disagreed with the manifest, so what follows can't be trusted`
	for _, f := range []string{"w/f01.txt", "w/f02.txt"} {
		assert.Contains(t, stats.Errors, f+": not restored: "+doubt)
	}
	assert.Contains(t, stats.Errors, fmt.Sprintf("%s: %d more file(s) not restored, among them w/f03.txt, w/f04.txt, "+
		"w/f05.txt (first cause: w/f03.txt: not restored: %s)", walked, unproved-2, doubt))
	assert.Contains(t, joined, "NoSuchKey: "+m.Prefix+"/"+gone, "the other chunk's failure is recorded too")
}
