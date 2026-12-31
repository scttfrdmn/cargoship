package manifest

import (
	"archive/tar"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/klauspost/compress/zstd"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const walkKey = "chunk-0.tar.zst"

// walkFiles are a chunk's three members, walked in this order: b is the one
// whose manifest entry disagrees with the archive.
var walkFiles = []framedFile{
	{"data/a.txt", []byte("cargoship-test 3165 a, before the member")},
	{"data/b.txt", []byte("cargoship-test 3165 b, the member that doesn't match")},
	{"data/c.txt", []byte("cargoship-test 3165 c, after the member")},
}

// walkManifest is a manifest of walkFiles in object, one unframed chunk that
// BatchRestore walks. Each file records its checksum, except a when held:
// then the chunk's checksum vouches for it, so a is held until the walk ends
// (#978).
func walkManifest(object []byte, held bool) *Manifest {
	m := framedManifest(walkKey, walkFiles, nil, nil)
	m.ChecksumAlgorithm = ChecksumAlgorithmSHA256
	sum := sha256.Sum256(object)
	m.Chunks[0].Checksum = hex.EncodeToString(sum[:])
	for i, f := range walkFiles {
		s := sha256.Sum256(f.content)
		m.Files[i].Checksum = hex.EncodeToString(s[:])
	}
	if held {
		m.Files[0].Checksum = ""
	}
	m.TotalFiles = int64(len(m.Files))
	m.TotalChunks = 1
	return m
}

// walkRestore restores every file of m from object, verifying, and returns
// the restore's stats with the destination.
func walkRestore(t *testing.T, m *Manifest, object []byte, paths ...string) (*RestoreStats, string) {
	t.Helper()
	dest := t.TempDir()
	stats, err := NewSelectiveExtractor(m, &rangeDownloader{object: object, honorRange: true}, 0).SetVerify(true).
		BatchRestore(restoreCtx(t), paths, dest)
	require.NoError(t, err)
	return stats, dest
}

// assertRestored checks that each of files is at dest with its content.
func assertRestored(t *testing.T, dest string, files ...framedFile) {
	t.Helper()
	for _, f := range files {
		got, err := os.ReadFile(filepath.Join(dest, filepath.FromSlash(f.name)))
		if assert.NoError(t, err, "%s should be restored", f.name) {
			assert.Equal(t, f.content, got, f.name)
		}
	}
}

// assertAbsent checks that none of names is at dest.
func assertAbsent(t *testing.T, dest string, names ...string) {
	t.Helper()
	for _, name := range names {
		_, err := os.Lstat(filepath.Join(dest, filepath.FromSlash(name)))
		assert.True(t, os.IsNotExist(err), "%s must not be restored: %v", name, err)
	}
}

// TestBatchRestore_AWalkedMemberThatDoesntMatchFailsAlone pins #3165. With
// verification on, a member of a walked chunk whose size isn't the one the
// manifest records stopped the walk there, as did one whose checksum isn't:
// every file the walk hadn't restored failed with that one member's error,
// counted with it and unnamed, those after it and those before it held for
// the chunk's checksum. The member's bytes are read in full, or skipped by the
// header's size, so the stream goes on: only that file fails, and it is named.
func TestBatchRestore_AWalkedMemberThatDoesntMatchFailsAlone(t *testing.T) {
	object := plainTarZst(t, walkFiles)
	for _, tc := range []struct {
		name string
		edit func(b *FileEntry)
		want string
	}{
		{"its size", func(b *FileEntry) { b.Size++ }, `data/b.txt in chunk "` + walkKey + `": the archive holds`},
		{"its checksum", func(b *FileEntry) { b.Checksum = strings.Repeat("0", 64) },
			`checksum mismatch for data/b.txt in chunk "` + walkKey + `"`},
	} {
		for _, held := range []bool{false, true} {
			name := tc.name
			if held {
				name += "/a held for the chunk's checksum"
			}
			t.Run(name, func(t *testing.T) {
				m := walkManifest(object, held)
				tc.edit(&m.Files[1])
				stats, dest := walkRestore(t, m, object, "data/a.txt", "data/b.txt", "data/c.txt")
				assert.Equal(t, int64(2), stats.Restored, "a and c are restored: %v", stats.Errors)
				assert.Equal(t, int64(1), stats.Failed, "only b fails: %v", stats.Errors)
				require.Len(t, stats.Errors, 1)
				assert.Contains(t, stats.Errors[0], tc.want)
				assert.Zero(t, stats.FailedUnnamed(len(stats.Errors)), "the failed file is named")
				assertRestored(t, dest, walkFiles[0], walkFiles[2])
				assertAbsent(t, dest, "data/b.txt")
				noTempFiles(t, filepath.Join(dest, "data"))
			})
		}
	}
}

// hostileMiddleChunk is walkFiles as a .tar.zst whose b member's header
// claims size bytes, far more than the stream holds after it: the shape of a
// corrupt or crafted header (#985). c's member and the archive's end lie
// inside what b claims, so a walk that skips b by its size reads to the end
// of the stream, short.
func hostileMiddleChunk(t *testing.T, size int64) []byte {
	t.Helper()
	var raw bytes.Buffer
	tw := tar.NewWriter(&raw)
	a, b, c := walkFiles[0], walkFiles[1], walkFiles[2]
	require.NoError(t, tw.WriteHeader(&tar.Header{Name: a.name, Mode: 0o644, Size: int64(len(a.content))}))
	_, err := tw.Write(a.content)
	require.NoError(t, err)
	require.NoError(t, tw.Flush())
	require.NoError(t, tw.WriteHeader(&tar.Header{Name: b.name, Mode: 0o644, Size: size, Typeflag: tar.TypeReg}))
	raw.Write(b.content) // under the header, not through tw, which would demand size bytes
	raw.Write(make([]byte, 512-len(b.content)%512))
	var rest bytes.Buffer
	cw := tar.NewWriter(&rest)
	require.NoError(t, cw.WriteHeader(&tar.Header{Name: c.name, Mode: 0o644, Size: int64(len(c.content))}))
	_, err = cw.Write(c.content)
	require.NoError(t, err)
	require.NoError(t, cw.Close())
	raw.Write(rest.Bytes())
	var out bytes.Buffer
	zw, err := zstd.NewWriter(&out)
	require.NoError(t, err)
	_, err = zw.Write(raw.Bytes())
	require.NoError(t, err)
	require.NoError(t, zw.Close())
	return out.Bytes()
}

// TestBatchRestore_AWalkStoppedByItsStreamNamesEachFile pins #3165's other
// half. A header claiming more than the stream holds (#985) fails its file,
// and the walk that skips it by that size finds the stream broken: the walk
// stops there. The files that fail with it, the files after it and a file
// held for the chunk's checksum, are named with what stopped the walk, where
// they were counted under one error that named none of them. They share one
// entry of RestoreStats.Errors (the #3179 review, round 1, 3), so a walk that
// leaves many files can't fill the entries' cap.
func TestBatchRestore_AWalkStoppedByItsStreamNamesEachFile(t *testing.T) {
	for _, held := range []bool{false, true} {
		name := "a has a checksum"
		if held {
			name = "a held for the chunk's checksum"
		}
		t.Run(name, func(t *testing.T) {
			object := hostileMiddleChunk(t, 1<<40)
			m := walkManifest(object, held)
			stats, dest := walkRestore(t, m, object, "data/a.txt", "data/b.txt", "data/c.txt")
			stopped := []string{"data/c.txt"} // the files that fail with what stopped the walk
			if held {
				stopped = []string{"data/a.txt", "data/c.txt"}
			}
			failed := append([]string{"data/b.txt"}, stopped...)
			assert.Equal(t, int64(3-len(failed)), stats.Restored, "%v", stats.Errors)
			assert.Equal(t, int64(len(failed)), stats.Failed, "%v", stats.Errors)
			assert.Zero(t, stats.FailedUnnamed(len(stats.Errors)), "each failed file is named: %v", stats.Errors)
			require.Len(t, stats.Errors, 2, "b's entry, and one for the files the walk left: %v", stats.Errors)
			assert.Contains(t, stats.Errors[0], `data/b.txt in chunk "`+walkKey+`": the archive holds 1099511627776 bytes`,
				"b fails with its own size first")
			assert.Equal(t, fmt.Sprintf(`tar read of chunk %q: unexpected EOF: %d file(s) not restored: %s`, walkKey,
				len(stopped), strings.Join(stopped, ", ")), stats.Errors[1], "what stopped the walk, and the files it left")
			if !held {
				assertRestored(t, dest, walkFiles[0])
			}
			assertAbsent(t, dest, failed...)
			noTempFiles(t, filepath.Join(dest, "data"))
		})
	}
}

// TestBatchRestore_AnOriginalOfTheWrongSizeStillGivesItsDuplicate: under
// #3165, an original whose member's size isn't the one the manifest records
// fails alone, and its member, unread for it, is still read for its
// duplicate, which is matched by its content hash (#970), and the chunk's
// other file is restored. The walk stopped at the original, and failed all
// three.
func TestBatchRestore_AnOriginalOfTheWrongSizeStillGivesItsDuplicate(t *testing.T) {
	fx := newDedupFixture(t, false)
	for i := range fx.m.Files {
		if fx.m.Files[i].Path == dedupOrig {
			fx.m.Files[i].Size++
		}
	}
	stats, dest := walkRestore(t, fx.m, fx.object, dedupOrig, dedupOther, dedupDup)
	assert.Equal(t, int64(2), stats.Restored, "%v", stats.Errors)
	assert.Equal(t, int64(1), stats.Failed, "%v", stats.Errors)
	require.Len(t, stats.Errors, 1)
	assert.Contains(t, stats.Errors[0], dedupOrig+` in chunk "chunk-0.tar.zst": the archive holds`)
	got, err := os.ReadFile(filepath.Join(dest, filepath.FromSlash(dedupDup)))
	require.NoError(t, err)
	assert.Equal(t, fx.shared, got)
	assertAbsent(t, dest, dedupOrig)
	_, err = os.Stat(filepath.Join(dest, filepath.FromSlash(dedupOther)))
	assert.NoError(t, err, "the chunk's other file is restored")
}
