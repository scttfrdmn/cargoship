//go:build darwin || linux

package manifest

import (
	"bytes"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// tempsIn2533 is the restore temporary files in dir.
func tempsIn2533(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	var temps []string
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), restoreTempPrefix) {
			temps = append(temps, e.Name())
		}
	}
	return temps
}

// leftClause2533 is the clause a file's failure gains for its temporary
// file at path, left there for reason (discard).
func leftClause2533(path, reason string) string {
	return fmt.Sprintf("its temporary file %q, holding the bytes written for it (not a restored copy), is left there, as "+
		"it couldn't be removed (%s): %s", path, reason, deleteLeftOnce)
}

// TestRestore_NamesATemporaryFileItCouldntRemove pins #2533. A restore
// writes each file to a temporary file beside it and renames that into
// place. In a directory that lets a file be made and none be removed
// (noRemoval2490: under an ACL on macOS, append-only on Linux, which the CI
// job that makes such directories with sudo runs it in), the rename fails,
// and so does the remove of the temporary file after it: the file's bytes
// were left there, under a .cargoship-restore-<hex>.tmp name, and only the
// file's own failure was said. Its failure names the temporary file now,
// where it is, why it is left, and when it can be deleted, as #2523 names a
// probe it couldn't remove. So does any other failure that discards it,
// such as a checksum mismatch, and the words say its bytes aren't a
// restored copy (the #2552 review, N2). A chunk member read only to match
// a duplicate, which no file's failure is about, is said on the restore's
// warnings, and the chunk's other files restore (the #2552 review, F1).
func TestRestore_NamesATemporaryFileItCouldntRemove(t *testing.T) {
	t.Run("a write", func(t *testing.T) {
		dest, reason := noRemoval2490(t, "temp-write")
		root, err := os.OpenRoot(dest)
		require.NoError(t, err)
		t.Cleanup(func() { _ = root.Close() })

		err = writeContained(root, "x.txt", []byte("cargoship-test 2533 write\n"), 0o644)
		require.Error(t, err, "the rename is refused")
		left := tempsIn2533(t, dest)
		require.Len(t, left, 1, "the temporary file is left: %v", err)
		assert.ErrorContains(t, err, leftClause2533(filepath.Join(dest, left[0]), reason))
	})

	// The #2552 review, mutant M1: once named, a temporary file is named once,
	// however often it is discarded after.
	t.Run("named once", func(t *testing.T) {
		dest, _ := noRemoval2490(t, "temp-once")
		root, err := os.OpenRoot(dest)
		require.NoError(t, err)
		t.Cleanup(func() { _ = root.Close() })

		a, err := createAtomic(root, "y.txt", 0o644)
		require.NoError(t, err)
		_, err = a.Write([]byte("cargoship-test 2533 once\n"))
		require.NoError(t, err)
		err = a.commit()
		require.ErrorContains(t, err, "its temporary file", "the rename's failure names it")
		assert.NoError(t, a.abort(), "an abort after says nothing of it again")
		assert.Len(t, tempsIn2533(t, dest), 1)
	})

	t.Run("a restore", func(t *testing.T) {
		const key = "backups/uploads/20260909-frame/shard-0/chunk-0.tar.zst"
		a := framedFile{"a.txt", bytes.Repeat([]byte("cargoship-test 2533 restore|"), 64)}
		m := framedManifest(key, []framedFile{a}, nil, nil)
		m.ChecksumAlgorithm = ChecksumAlgorithmSHA256
		m.Files[0].Checksum = sha256hex(a.content)
		client := &rangeDownloader{object: plainTarZst(t, []framedFile{a}), honorRange: true}
		dest, reason := noRemoval2490(t, "temp-restore")

		stats, err := NewSelectiveExtractor(m, client, 0).BatchRestore(restoreCtx(t), []string{a.name}, dest)
		require.NoError(t, err)
		assert.Equal(t, int64(1), stats.Failed)
		left := tempsIn2533(t, dest)
		require.Len(t, left, 1, "the temporary file is left: %v", stats.Errors)
		assert.Contains(t, strings.Join(stats.Errors, "\n"), leftClause2533(filepath.Join(dest, left[0]), reason),
			"the failure names it")
	})

	// The #2552 review, N1 and N2: a file whose bytes don't match its
	// checksum leaves them in its temporary file, named after the mismatch.
	t.Run("a checksum mismatch", func(t *testing.T) {
		const key = "backups/uploads/20260909-frame/shard-0/chunk-0.tar.zst"
		a := framedFile{"a.txt", bytes.Repeat([]byte("cargoship-test 2533 mismatch|"), 64)}
		m := framedManifest(key, []framedFile{a}, nil, nil)
		m.ChecksumAlgorithm = ChecksumAlgorithmSHA256
		m.Files[0].Checksum = sha256hex([]byte("cargoship-test 2533: not a.txt's bytes"))
		client := &rangeDownloader{object: plainTarZst(t, []framedFile{a}), honorRange: true}
		dest, reason := noRemoval2490(t, "temp-mismatch")

		stats, err := NewSelectiveExtractor(m, client, 0).BatchRestore(restoreCtx(t), []string{a.name}, dest)
		require.NoError(t, err)
		assert.Equal(t, int64(1), stats.Failed)
		left := tempsIn2533(t, dest)
		require.Len(t, left, 1, "the temporary file is left: %v", stats.Errors)
		errs := strings.Join(stats.Errors, "\n")
		assert.Contains(t, errs, "checksum mismatch for a.txt in chunk")
		assert.Contains(t, errs, "stored data does not match manifest; "+leftClause2533(filepath.Join(dest, left[0]), reason))
	})

	// The #2552 review, F1: c/other.bin is restored. a/orig.bin isn't
	// requested, but is b/dup.bin's size, so it is read to a scratch file at
	// the top of the destination to match b/dup.bin against, and matches
	// nothing (b/dup.bin names content no member holds). The scratch file
	// can't be removed, and that was said nowhere; as the chunk's error, it
	// would end the chunk before c/other.bin, and say it of both files.
	t.Run("a chunk member read for a duplicate", func(t *testing.T) {
		fx := newDedupFixture(t, false)
		dup := &fx.m.Files[len(fx.m.Files)-1]
		dup.DuplicateOfHash = hex.EncodeToString(make([]byte, 32))
		dup.Checksum = dup.DuplicateOfHash
		dest, reason := noRemoval2490(t, "temp-scratch")
		var warned bytes.Buffer
		se := NewSelectiveExtractor(fx.m, &rangeDownloader{object: fx.object, honorRange: true}, 0)
		se.warn = &warned

		stats, err := se.BatchRestore(restoreCtx(t), []string{dedupOther, dedupDup}, dest)
		require.NoError(t, err)
		assert.Equal(t, int64(1), stats.Restored, "c/other.bin is restored: %v", stats.Errors)
		assert.Equal(t, int64(1), stats.Failed, "b/dup.bin fails, for its own reason: %v", stats.Errors)
		assert.FileExists(t, filepath.Join(dest, filepath.FromSlash(dedupOther)))
		left := tempsIn2533(t, dest)
		require.Len(t, left, 1, "the scratch file is left")
		path := filepath.Join(dest, left[0])
		assert.Contains(t, warned.String(), fmt.Sprintf("⚠️  Couldn't remove %q, a temporary file holding a chunk "+
			"member the restore read to match a duplicate, so it is left there (%s): %s\n", path, reason, deleteLeftOnce))
		errs := strings.Join(stats.Errors, "\n")
		assert.NotContains(t, errs, left[0], "no file's failure is about it")
		assert.Contains(t, errs, fmt.Sprintf("missing from chunk %q: %s", "chunk-0.tar.zst", dedupDup),
			"b/dup.bin's own reason is kept")
	})

	// Here b/dup.bin names a/orig.bin's content, but a checksum that isn't
	// it. Since #3165 it fails alone, and the call that read the member goes
	// on, and doesn't fail: so, as above, the scratch file is said once, on
	// the warnings, not in b/dup.bin's failure. It was said in the call's
	// failure, which ended the chunk.
	t.Run("a chunk member read for a duplicate it doesn't match", func(t *testing.T) {
		fx := newDedupFixture(t, false)
		fx.m.Files[len(fx.m.Files)-1].Checksum = hex.EncodeToString(make([]byte, 32))
		dest, reason := noRemoval2490(t, "temp-scratch-mismatch")
		var warned bytes.Buffer
		se := NewSelectiveExtractor(fx.m, &rangeDownloader{object: fx.object, honorRange: true}, 0)
		se.warn = &warned

		stats, err := se.BatchRestore(restoreCtx(t), []string{dedupDup}, dest)
		require.NoError(t, err)
		assert.Equal(t, int64(1), stats.Failed)
		left := tempsIn2533(t, dest)
		require.Len(t, left, 1, "the scratch file is left: %v", stats.Errors)
		errs := strings.Join(stats.Errors, "\n")
		assert.Contains(t, errs, fmt.Sprintf("checksum mismatch for %s in chunk %q: stored data does not match manifest",
			dedupDup, "chunk-0.tar.zst"))
		assert.NotContains(t, errs, left[0], "no file's failure is about it")
		path := filepath.Join(dest, left[0])
		assert.Equal(t, 1, strings.Count(warned.String(), fmt.Sprintf("⚠️  Couldn't remove %q, a temporary file holding a "+
			"chunk member the restore read to match a duplicate, so it is left there (%s): %s\n", path, reason,
			deleteLeftOnce)), "it is said once, on the warnings: %s", warned.String())
	})

	// The #3179 review, round 3, finding 2: a walk's files that fail alone
	// take three entries of RestoreStats.Errors, and the rest share one more,
	// which said only the first of theirs. So the temporary files of the
	// fifth and on were said nowhere. Each temporary file a failure leaves is
	// said on the warnings now, those of the failures the entries fold in
	// too.
	t.Run("the files a walk fails alone", func(t *testing.T) {
		const key = "backups/uploads/20260909-frame/shard-0/chunk-0.tar.zst"
		var files []framedFile
		for i := range 5 {
			files = append(files, framedFile{fmt.Sprintf("f%d.txt", i), []byte(fmt.Sprintf("cargoship-test 3179 temp %d|", i))})
		}
		m := framedManifest(key, files, nil, nil)
		m.ChecksumAlgorithm = ChecksumAlgorithmSHA256
		for i := range m.Files {
			m.Files[i].Checksum = sha256hex([]byte("cargoship-test 3179: not this file's bytes"))
		}
		dest, reason := noRemoval2490(t, "temp-walk")
		var warned bytes.Buffer
		se := NewSelectiveExtractor(m, &rangeDownloader{object: plainTarZst(t, files), honorRange: true}, 0)
		se.warn = &warned

		var targets []string
		for _, f := range files {
			targets = append(targets, f.name)
		}
		stats, err := se.BatchRestore(restoreCtx(t), targets, dest)
		require.NoError(t, err)
		assert.Equal(t, int64(5), stats.Failed, "%v", stats.Errors)
		require.Len(t, stats.Errors, 4, "three, and one for the rest: %v", stats.Errors)
		left := tempsIn2533(t, dest)
		require.Len(t, left, 5, "each file's temporary file is left: %v", stats.Errors)
		for _, name := range left {
			assert.Equal(t, 1, strings.Count(warned.String(), fmt.Sprintf("⚠️  Couldn't remove %q, a temporary file "+
				"holding bytes the restore wrote (not a restored copy), so it is left there (%s): %s\n",
				filepath.Join(dest, name), reason, deleteLeftOnce)), "each is said once, on the warnings: %s", warned.String())
		}
	})
}
