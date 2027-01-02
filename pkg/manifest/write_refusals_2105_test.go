package manifest

import (
	"bytes"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// refuseAt is a write-time check (SelectiveExtractor.atWrite) that refuses
// each path whose last name is one of names, as Windows' check refuses a name
// that opens another file through its 8.3 alias (#2105 item 4).
func refuseAt(names ...string) func(*os.Root, string) error {
	return func(_ *os.Root, rel string) error {
		if slices.Contains(names, path.Base(rel)) {
			return &aliasedWriteError{fmt.Errorf("refusing to restore %s: the stand-in refusal", rel)}
		}
		return nil
	}
}

// TestBatchRestore_ARefusedOriginalOrDuplicateFailsAlone pins #2105 review's
// L1 on every platform. A member that a --enable-dedup duplicate is written
// from, and the duplicate, go through writeMemberAndDuplicates, and a
// refusal of either as it was written was the group's error: the rest of the
// chunk failed under its reason (refusing orig.bin with verify off: 0
// restored, 3 failed). Each fails alone now, and the others restore with
// their bytes, the duplicate copied from a refused original's. That covers
// an original held for its chunk's proof (verify on, #978), and a scratch
// copy of an original not asked for, which becomes the next duplicate when
// the first is refused.
func TestBatchRestore_ARefusedOriginalOrDuplicateFailsAlone(t *testing.T) {
	const dup2 = "b/dup2.bin"
	for _, tc := range []struct {
		name    string
		verify  bool
		targets []string
		refuse  string
	}{
		{"the original", false, []string{dedupOrig, dedupOther, dedupDup}, "orig.bin"},
		{"the original, held", true, []string{dedupOrig, dedupOther, dedupDup}, "orig.bin"},
		{"the duplicate", false, []string{dedupOrig, dedupOther, dedupDup}, "dup.bin"},
		{"the duplicate of a held original", true, []string{dedupOrig, dedupOther, dedupDup}, "dup.bin"},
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
			se.atWrite = refuseAt(tc.refuse)
			stats, err := se.BatchRestore(restoreCtx(t), tc.targets, dest)
			require.NoError(t, err)
			assert.Equal(t, int64(len(tc.targets)-1), stats.Restored, "reasons: %v", stats.Errors)
			assert.Equal(t, int64(1), stats.Failed)
			require.Len(t, stats.Errors, 1)
			assert.Contains(t, stats.Errors[0], "the stand-in refusal")
			assert.Contains(t, stats.Errors[0], tc.refuse)
			for _, p := range tc.targets {
				got, rerr := os.ReadFile(filepath.Join(dest, filepath.FromSlash(p)))
				if path.Base(p) == tc.refuse {
					assert.ErrorIs(t, rerr, os.ErrNotExist, "%s is refused", p)
					continue
				}
				require.NoError(t, rerr, "%s is restored", p)
				if p != dedupOther {
					assert.True(t, bytes.Equal(fx.shared, got), "%s holds the original's bytes", p)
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

// TestBatchRestore_ARefusedFileOfADirectObjectFailsAlone is L1's other path:
// files of one direct object (writeDirectFiles) are each written from the
// object's bytes, and a refusal of one as it was written stopped the rest.
// The others restore now, from the refused first file's bytes too.
func TestBatchRestore_ARefusedFileOfADirectObjectFailsAlone(t *testing.T) {
	content := bytes.Repeat([]byte("direct object "), 200)
	for _, refuse := range []string{"a.txt", "b.txt"} {
		t.Run(refuse, func(t *testing.T) {
			m := &Manifest{Version: ManifestVersion, Bucket: "b", CompressionType: "none", SourcePath: "/src",
				Files: []FileEntry{{Path: "/src/a.txt", Size: int64(len(content)), S3Key: "k", ObjectETag: "e", Mode: new(uint32(0o644))},
					{Path: "/src/b.txt", Size: int64(len(content)), S3Key: "k", ObjectETag: "e", Mode: new(uint32(0o644))},
					{Path: "/src/c.txt", Size: int64(len(content)), S3Key: "k", ObjectETag: "e", Mode: new(uint32(0o644))}}}
			m.TotalFiles = int64(len(m.Files))
			dest := t.TempDir()
			se := NewSelectiveExtractor(m, &mockS3Client{chunks: map[string][]byte{"k": content}}, 0)
			se.atWrite = refuseAt(refuse)
			stats, err := se.BatchRestore(restoreCtx(t), []string{"/src/a.txt", "/src/b.txt", "/src/c.txt"}, dest)
			require.NoError(t, err)
			assert.Equal(t, int64(2), stats.Restored, "reasons: %v", stats.Errors)
			assert.Equal(t, int64(1), stats.Failed)
			require.Len(t, stats.Errors, 1)
			assert.Contains(t, stats.Errors[0], "refusing to restore "+refuse+": the stand-in refusal")
			for _, name := range []string{"a.txt", "b.txt", "c.txt"} {
				got, rerr := os.ReadFile(filepath.Join(dest, name))
				if name == refuse {
					assert.ErrorIs(t, rerr, os.ErrNotExist)
					continue
				}
				require.NoError(t, rerr)
				assert.True(t, bytes.Equal(content, got), "%s holds the object's bytes", name)
			}
			noTempFiles(t, dest)
		})
	}
}
