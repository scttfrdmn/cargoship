package manifest

import (
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// file2615 is a file of a #2615 fixture: its recorded path and its bytes.
type file2615 struct {
	path    string
	content []byte
}

// fixture2615 is a manifest of files stored as layout says, "chunked" (one
// tar.zst chunk), "framed" (one chunk with a frame index, read a frame at a
// time) or "direct" (an object each), each with its checksum, and the
// downloader that serves it.
func fixture2615(t *testing.T, layout string, files []file2615) (*Manifest, S3Downloader) {
	t.Helper()
	const key = "uploads/u2615/shard-0/chunk-0.tar.zst"
	ordered := make([]framedFile, len(files))
	for i, f := range files {
		ordered[i] = framedFile{name: f.path, content: f.content}
	}
	switch layout {
	case "framed":
		obj, frames, offsets := buildStdlibFramedChunk(t, ordered, 1)
		m := framedManifest(key, ordered, frames, offsets)
		m.Chunks[0].CompressedSize = int64(len(obj))
		for i := range m.Files {
			m.Files[i].Checksum = sha256hexIndep(files[i].content)
		}
		m.ChecksumAlgorithm, m.TotalFiles, m.TotalChunks = ChecksumAlgorithmSHA256, int64(len(m.Files)), 1
		return m, &rangeDownloader{object: obj, honorRange: true}
	case "direct":
		m := &Manifest{Version: ManifestVersion, UploadID: "u2615", Bucket: "b", CompressionType: "none",
			ChecksumAlgorithm: ChecksumAlgorithmSHA256}
		objects := map[string][]byte{}
		for i, f := range files {
			k := fmt.Sprintf("uploads/u2615/files/%d", i)
			objects[k] = f.content
			m.Files = append(m.Files, FileEntry{Path: f.path, Size: int64(len(f.content)), S3Key: k,
				Checksum: sha256hexIndep(f.content), ObjectETag: "e", Mode: new(uint32(0o644))})
		}
		m.TotalFiles = int64(len(m.Files))
		return m, &mockS3Client{chunks: objects}
	}
	m := &Manifest{Version: ManifestVersion, UploadID: "u2615", Bucket: "b", CompressionType: "zstd",
		ChecksumAlgorithm: ChecksumAlgorithmSHA256, Chunks: []ChunkEntry{{ID: 0, S3Key: key, FileCount: len(files)}}}
	for _, f := range files {
		m.Files = append(m.Files, FileEntry{Path: f.path, Size: int64(len(f.content)), S3Key: key,
			Checksum: sha256hexIndep(f.content), ObjectETag: "e", Mode: new(uint32(0o644))})
	}
	m.TotalFiles, m.TotalChunks = int64(len(m.Files)), 1
	return m, &mockS3Client{chunks: map[string][]byte{key: plainTarZst(t, ordered)}}
}

// paths2615 is the recorded paths of files.
func paths2615(files []file2615) []string {
	out := make([]string, len(files))
	for i, f := range files {
		out[i] = f.path
	}
	return out
}

// TestBatchRestore_AFileAtItsNameWhenPublishedIsntReplaced pins #2615 on
// every platform. A restore published each file with a rename that replaced
// whatever was at its name by then. So under the default policy, which
// refuses files already at the destination, and under --skip-existing,
// which keeps them, a file that took the name after the restore checked the
// destination was replaced, and the restore exited 0: in a directory under
// the destination that ignores case, sub/a.txt replaced sub/A.txt. The
// write-time check (atWrite) stands in for that file here, writing one at
// the name just before the publish. The publish refuses to replace it now,
// and fails that file alone; only --overwrite replaces it, as before.
func TestBatchRestore_AFileAtItsNameWhenPublishedIsntReplaced(t *testing.T) {
	files := []file2615{
		{"sub/a.txt", []byte("cargoship-test 2615 a, from the archive\n")},
		{"sub/b.txt", []byte("cargoship-test 2615 b, from the archive\n")},
	}
	planted := []byte("cargoship-test 2615: at a.txt's name since the restore checked it\n")
	for _, layout := range []string{"chunked", "framed", "direct"} {
		for _, tc := range []struct {
			name     string
			policy   ExistingFilePolicy
			replaced bool
		}{
			{"refuse", ExistingRefuse, false},
			{"skip-existing", ExistingSkip, false},
			{"overwrite", ExistingOverwrite, true},
		} {
			t.Run(layout+"/"+tc.name, func(t *testing.T) {
				m, client := fixture2615(t, layout, files)
				dest := t.TempDir()
				se := NewSelectiveExtractor(m, client, 0).SetExisting(tc.policy)
				se.atWrite = func(root *os.Root, rel string) error {
					if path.Base(rel) == "a.txt" {
						require.NoError(t, root.WriteFile(rel, planted, 0o644))
					}
					return nil
				}
				stats, err := se.BatchRestore(restoreCtx(t), paths2615(files), dest)
				require.NoError(t, err)
				got, err := os.ReadFile(filepath.Join(dest, "sub", "a.txt"))
				require.NoError(t, err)
				if tc.replaced {
					assert.Equal(t, int64(2), stats.Restored, "reasons: %v", stats.Errors)
					assert.Equal(t, string(files[0].content), string(got), "--overwrite replaces it")
				} else {
					assert.Equal(t, int64(1), stats.Restored, "reasons: %v", stats.Errors)
					assert.Equal(t, int64(1), stats.Failed, "the file whose name was taken fails")
					require.Len(t, stats.Errors, 1)
					assert.Contains(t, stats.Errors[0], "refusing to restore sub/a.txt")
					assert.Equal(t, string(planted), string(got), "what took the name is left as it is")
				}
				b, err := os.ReadFile(filepath.Join(dest, "sub", "b.txt"))
				require.NoError(t, err, "the other file is restored")
				assert.Equal(t, string(files[1].content), string(b))
				noTempFiles(t, filepath.Join(dest, "sub"))
			})
		}
	}
}

// foldingSubdir returns a new destination whose directory sub ignores case
// while the destination's own probe (caseInsensitive) says it doesn't, the
// layout of #2615: on Linux an ext4 casefold directory (makeFolding), where
// the filesystem has the feature. Elsewhere, where the temporary directory
// ignores case (macOS's APFS, Windows' NTFS), forced is set, and the
// restore's probes are to be made to answer as a case-sensitive
// destination's would. It skips the test where it can make neither.
func foldingSubdir(t *testing.T) (dest string, forced bool) {
	t.Helper()
	dest = t.TempDir()
	sub := filepath.Join(dest, "sub")
	require.NoError(t, os.Mkdir(sub, 0o755))
	if makeFolding(t, sub) {
		return dest, false
	}
	root, err := os.OpenRoot(dest)
	require.NoError(t, err)
	fold, err := caseInsensitive(root, io.Discard)
	_ = root.Close()
	if err != nil || !fold {
		t.Skip("no directory here ignores case: no ext4 casefold directory can be made, and the temporary directory keeps case")
	}
	return dest, true
}

// TestBatchRestore_ACaseInsensitiveSubdirectoryDoesntMergeTwoFiles pins
// #2615 with its layout: a destination that keeps case, and a directory
// under it that doesn't. The restore probes case only at the destination, so
// it took sub/A.txt and sub/a.txt for two files, and wrote the second over
// the first: both counted as restored, one was on disk, and the restore
// exited 0. Each layout's publish refuses to replace the file now, under the
// policies that keep what is at the destination, so the second fails.
func TestBatchRestore_ACaseInsensitiveSubdirectoryDoesntMergeTwoFiles(t *testing.T) {
	for _, layout := range []string{"chunked", "framed", "direct"} {
		for policy, name := range map[ExistingFilePolicy]string{ExistingRefuse: "refuse", ExistingSkip: "skip-existing"} {
			t.Run(layout+"/"+name, func(t *testing.T) {
				assertNoMerge2615(t, layout, policy, nil, publishHooks{})
			})
		}
	}
}

// assertNoMerge2615 checks that a restore under policy of sub/A.txt and
// sub/a.txt, stored as layout says, to a directory sub that ignores case
// (foldingSubdir), restores one and refuses the other, and doesn't merge
// them. atWrite, when set, is the extractor's write-time check.
func assertNoMerge2615(t *testing.T, layout string, policy ExistingFilePolicy, atWrite func(*os.Root, string) error,
	publish publishHooks) {
	t.Helper()
	files := []file2615{
		{"sub/A.txt", []byte("cargoship-test 2615 upper-case A\n")},
		{"sub/a.txt", []byte("cargoship-test 2615 lower-case a, longer\n")},
	}
	byName := map[string][]byte{"A.txt": files[0].content, "a.txt": files[1].content}
	dest, forced := foldingSubdir(t)
	m, client := fixture2615(t, layout, files)
	se := NewSelectiveExtractor(m, client, 0).SetExisting(policy)
	se.atWrite = atWrite
	se.publish = publish
	if forced {
		keeps := func(*os.Root) (bool, error) { return false, nil }
		se.caseProbe, se.normProbe = keeps, keeps
	}
	stats, err := se.BatchRestore(restoreCtx(t), paths2615(files), dest)
	require.NoError(t, err)
	assert.Equal(t, int64(1), stats.Restored, "reasons: %v", stats.Errors)
	assert.Equal(t, int64(1), stats.Failed, "one of the two is refused, not merged into the other")
	require.Len(t, stats.Errors, 1)
	assert.Contains(t, stats.Errors[0], "refusing to restore sub/")
	entries, err := os.ReadDir(filepath.Join(dest, "sub"))
	require.NoError(t, err)
	require.Len(t, entries, 1, "one file, and no temporary file left")
	name := entries[0].Name()
	got, err := os.ReadFile(filepath.Join(dest, "sub", name))
	require.NoError(t, err)
	assert.Equal(t, string(byName[name]), string(got), "the file restored keeps its own bytes")
}

// TestBatchRestore_ADuplicateWhoseNameIsTakenFailsAlone is #2615 for the
// files a chunk member is copied to (writeMemberAndDuplicates): its own
// file, held for its chunk's proof or not, and each --enable-dedup
// duplicate, the first of which a scratch copy of an original not asked for
// becomes. A publish refused for a name taken since the restore checked the
// destination fails that file alone, as a write-time refusal does (#2105
// review, L1): the others are written from its bytes, and a scratch copy
// refused at one duplicate becomes the next.
func TestBatchRestore_ADuplicateWhoseNameIsTakenFailsAlone(t *testing.T) {
	const dup2 = "b/dup2.bin"
	planted := []byte("cargoship-test 2615: at this name since the restore checked it\n")
	for _, tc := range []struct {
		name    string
		verify  bool
		targets []string
		taken   string
	}{
		{"the original", false, []string{dedupOrig, dedupOther, dedupDup}, "orig.bin"},
		{"the original, held", true, []string{dedupOrig, dedupOther, dedupDup}, "orig.bin"},
		{"the duplicate", false, []string{dedupOrig, dedupOther, dedupDup}, "dup.bin"},
		{"the first duplicate of an original not asked for", false, []string{dedupDup, dup2, dedupOther}, "dup.bin"},
		{"the second duplicate of an original not asked for", true, []string{dedupDup, dup2, dedupOther}, "dup2.bin"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fx := newDedupFixture(t, false)
			second := fx.m.Files[len(fx.m.Files)-1]
			second.Path = dup2
			fx.m.Files = append(fx.m.Files, second)
			fx.m.TotalFiles = int64(len(fx.m.Files))
			dest := t.TempDir()
			se := NewSelectiveExtractor(fx.m, &rangeDownloader{object: fx.object, honorRange: true}, 0).SetVerify(tc.verify)
			se.atWrite = func(root *os.Root, rel string) error {
				if path.Base(rel) == tc.taken {
					require.NoError(t, root.WriteFile(rel, planted, 0o644))
				}
				return nil
			}
			stats, err := se.BatchRestore(restoreCtx(t), tc.targets, dest)
			require.NoError(t, err)
			assert.Equal(t, int64(len(tc.targets)-1), stats.Restored, "reasons: %v", stats.Errors)
			assert.Equal(t, int64(1), stats.Failed)
			require.Len(t, stats.Errors, 1)
			assert.Contains(t, stats.Errors[0], "refusing to restore")
			assert.Contains(t, stats.Errors[0], tc.taken)
			for _, p := range tc.targets {
				got, rerr := os.ReadFile(filepath.Join(dest, filepath.FromSlash(p)))
				require.NoError(t, rerr, p)
				switch {
				case path.Base(p) == tc.taken:
					assert.Equal(t, string(planted), string(got), "%s is left as it is", p)
				case p != dedupOther:
					assert.Equal(t, string(fx.shared), string(got), "%s holds the original's bytes", p)
				}
			}
			for _, dir := range []string{dest, filepath.Join(dest, "a"), filepath.Join(dest, "b"), filepath.Join(dest, "c")} {
				if _, serr := os.Stat(dir); serr == nil {
					noTempFiles(t, dir)
				}
			}
		})
	}
}
