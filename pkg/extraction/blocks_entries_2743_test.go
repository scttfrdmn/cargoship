package extraction

import (
	"archive/tar"
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// blocks2743 sets BlockSize, and returns a set for extract2736.
func blocks2743(block int64) func(*Extractor) {
	return func(e *Extractor) { e.config.BlockSize = block }
}

// entries2743 sets MaxEntries, then runs also, if set.
func entries2743(n int64, also func(*Extractor)) func(*Extractor) {
	return func(e *Extractor) {
		e.config.MaxEntries = n
		if also != nil {
			also(e)
		}
	}
}

// files2743 is n regular files of size bytes, named under prefix.
func files2743(prefix string, n int, size int64) []entry2736 {
	entries := make([]entry2736, n)
	for i := range entries {
		entries[i] = entry2736{name: fmt.Sprintf("%sf%03d.bin", prefix, i), size: size}
	}
	return entries
}

// replacedOverLimit2743 is the error an entry that replaces a file, past
// the limit unless the file's blocks are given back, fails with: none, but
// ErrMaxBytes on Windows, whose link counts aren't read, so a replaced file
// is never credited for bytes another link may keep (#2750 review).
func replacedOverLimit2743() error {
	if runtime.GOOS == "windows" {
		return ErrMaxBytes
	}
	return nil
}

// TestExtract_AFileCountsTheBlocksItTakes pins #2743's bytes: MaxBytes
// counted a file's bytes, but a disk stores a file in whole blocks, so an
// archive of very many tiny files took about 4 KiB for each byte counted
// and could fill the disk inside the limit. With BlockSize set, a regular
// file counts the blocks it takes: a 1-byte file a whole block, an empty
// one none where MaxEntries bounds the entries.
func TestExtract_AFileCountsTheBlocksItTakes(t *testing.T) {
	const mib = 1 << 20
	for _, tc := range []struct {
		name    string
		entries []entry2736
		limit   int64
		block   int64
		wantErr error
		max     int64 // MaxEntries
	}{
		{"300 files of a byte, past 1 MiB in 4 KiB blocks", files2743("", 300, 1), mib, 4096, ErrMaxBytes, 0},
		{"300 files of a byte, counted in bytes", files2743("", 300, 1), mib, 0, nil, 0},
		{"300 empty files take no block", files2743("", 300, 0), 1, 4096, nil, 1000},
		{"a file a byte past a block takes two", []entry2736{{name: "a.bin", size: 4097}}, 8191, 4096, ErrMaxBytes, 0},
		{"a file a byte past a block fits two", []entry2736{{name: "a.bin", size: 4097}}, 8192, 4096, nil, 0},
		// A replaced file gives back the blocks it took, not its byte, where
		// no other link names it, which Windows doesn't read (#2750 review).
		{"a file of a byte replaced", []entry2736{{name: "a.bin", size: 1}, {name: "a.bin", size: 1}}, 4096, 4096,
			replacedOverLimit2743(), 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var e *Extractor
			_, _, err := extract2736(t, tar2736(t, true, tc.entries...), "blocks.tar.zst", tc.limit, true, nil,
				func(x *Extractor) { e = x; blocks2743(tc.block)(x); x.config.MaxEntries = tc.max })
			if tc.wantErr == nil {
				if err != nil {
					t.Fatalf("it failed: %v", err)
				}
				return
			}
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("it didn't fail with %v: %v", tc.wantErr, err)
			}
			if !strings.Contains(err.Error(), fmt.Sprintf("in %d-byte blocks", tc.block)) {
				t.Errorf("the error doesn't say it counts blocks: %v", err)
			}
			if e.written > tc.limit {
				t.Errorf("it counted %d bytes written, past its %d-byte limit", e.written, tc.limit)
			}
		})
	}
}

// TestExtract_AnExtractionCreatesNoMoreThanMaxEntries pins #2743's inodes:
// each file, directory and symlink an extraction creates is an inode, and
// a filesystem has a fixed number of them, so an archive of very many
// empty entries filled the disk's inode table inside any byte limit. With
// MaxEntries set, an extraction that would create more fails with
// ErrMaxEntries before it does.
func TestExtract_AnExtractionCreatesNoMoreThanMaxEntries(t *testing.T) {
	var dirs []entry2736
	for i := range 30 {
		dirs = append(dirs, entry2736{name: fmt.Sprintf("d%02d/", i), dir: true})
	}
	links := []entry2736{{name: "a.bin", size: 1}}
	for i := range 20 {
		links = append(links, entry2736{name: fmt.Sprintf("l%02d.bin", i), link: "a.bin"})
	}
	same := make([]entry2736, 50)
	for i := range same {
		same[i] = entry2736{name: "data.bin", size: 1}
	}

	for _, tc := range []struct {
		name    string
		entries []entry2736
		max     int64
		set     func(*Extractor)
		fails   bool
	}{
		{"50 files past 40", files2743("", 50, 1), 40, nil, true},
		{"50 files within 50", files2743("", 50, 1), 50, nil, false},
		{"30 directories and 20 files past 40", append(dirs, files2743("", 20, 0)...), 40, nil, true},
		{"a file's parents count", []entry2736{{name: "a/b/c/f.bin", size: 1}}, 3, nil, true},
		{"a file and its parents within 4", []entry2736{{name: "a/b/c/f.bin", size: 1}}, 4, nil, false},
		{"a file replaced 50 times is one", same, 1, nil, false},
		{"a directory named 100 times is one", dirs2736(100), 1, nil, false},
		{"hard links the filesystem makes are none", links, 1, nil, false},
		{"hard links it copies are each one", links, 1, noLink2736, true},
		{"no limit", files2743("", 50, 0), 0, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, _, err := extract2736(t, tar2736(t, true, tc.entries...), "entries.tar.zst", 1<<30, true, nil,
				entries2743(tc.max, tc.set))
			if !tc.fails {
				if err != nil {
					t.Fatalf("it failed: %v", err)
				}
				return
			}
			if !errors.Is(err, ErrMaxEntries) {
				t.Fatalf("past a limit of %d, it didn't fail with ErrMaxEntries: %v", tc.max, err)
			}
			if !strings.Contains(err.Error(), fmt.Sprintf("more than %d entries", tc.max)) {
				t.Errorf("the error doesn't name the limit: %v", err)
			}
			if n := count2743(t, dir); int64(n) > tc.max {
				t.Errorf("it created %d entries before it failed, more than %d", n, tc.max)
			}
		})
	}

	t.Run("negative limits", func(t *testing.T) {
		for _, c := range []ExtractorConfig{{MaxEntries: -1}, {BlockSize: -1}} {
			c.S3Client, c.Bucket, c.Key, c.OutputDir = &mockS3Client{}, "b", "a.tar", t.TempDir()
			if _, err := NewExtractor(&c); err == nil {
				t.Errorf("NewExtractor took %+v", c)
			}
		}
	})
}

// count2743 is the entries under dir.
func count2743(t *testing.T, dir string) int {
	t.Helper()
	n := 0
	var walk func(string)
	walk = func(d string) {
		des, err := os.ReadDir(d)
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				t.Fatal(err)
			}
			return
		}
		for _, de := range des {
			n++
			if de.IsDir() {
				walk(d + string(os.PathSeparator) + de.Name())
			}
		}
	}
	walk(dir)
	return n
}

// symlinks2743 is a tar of headers, each a symlink to target named by
// name(i), and of any more headers after them.
func symlinks2743(t *testing.T, n int, name func(int) string, target string, more ...*tar.Header) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	var hs []*tar.Header
	for i := range n {
		hs = append(hs, &tar.Header{Name: name(i), Typeflag: tar.TypeSymlink, Linkname: target, Mode: 0o777})
	}
	for _, h := range append(hs, more...) {
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// TestExtract_SymlinksAndDirectoriesCountWhatTheyTake pins the rest of
// #2743's blocks: a symlink takes its target, and a long one a block, and
// a directory takes a block, so an archive of very many of either took
// more of a disk than MaxBytes counted. A symlink an entry replaces gives
// back what it took, and one that replaces a file another link names is
// an inode of its own.
func TestExtract_SymlinksAndDirectoriesCountWhatTheyTake(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("creating symlinks on Windows needs a privilege the runner may not have")
	}
	const kib = 1 << 10
	many := func(i int) string { return fmt.Sprintf("l%03d", i) }
	one := func(int) string { return "l" }
	long := strings.Repeat("t", 1000)
	dirs := func(n int) []byte {
		var buf bytes.Buffer
		tw := tar.NewWriter(&buf)
		for i := range n {
			if err := tw.WriteHeader(&tar.Header{Name: fmt.Sprintf("d%03d/", i), Typeflag: tar.TypeDir, Mode: 0o755}); err != nil {
				t.Fatal(err)
			}
		}
		if err := tw.Close(); err != nil {
			t.Fatal(err)
		}
		return buf.Bytes()
	}

	for _, tc := range []struct {
		name    string
		archive []byte
		limit   int64
		block   int64
		wantErr bool
	}{
		{"300 symlinks past 1 MiB in 4 KiB blocks", symlinks2743(t, 300, many, "t"), 1024 * kib, 4096, true},
		{"300 symlinks of 1000 bytes past 256 KiB in bytes", symlinks2743(t, 300, many, long), 256 * kib, 0, true},
		{"300 symlinks of a byte within 1 KiB in bytes", symlinks2743(t, 300, many, "t"), kib, 0, false},
		{"a symlink rewritten 300 times", symlinks2743(t, 300, one, "t"), 4096, 4096, false},
		{"300 directories past 1 MiB in 4 KiB blocks", dirs(300), 1024 * kib, 4096, true},
		{"300 directories counted in bytes", dirs(300), 1, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var e *Extractor
			_, _, err := extract2736(t, tc.archive, "links.tar", tc.limit, true, nil,
				func(x *Extractor) { e = x; blocks2743(tc.block)(x) })
			if !tc.wantErr {
				if err != nil {
					t.Fatalf("it failed: %v", err)
				}
				return
			}
			if !errors.Is(err, ErrMaxBytes) {
				t.Fatalf("it didn't fail with ErrMaxBytes: %v", err)
			}
			if e.written > tc.limit {
				t.Errorf("it counted %d bytes written, past its %d-byte limit", e.written, tc.limit)
			}
		})
	}

	// A symlink "l" in place of a file, then one at a new path, "m": with
	// a limit of 1, only the file's own inode, freed, leaves room for "m".
	for _, linked := range []bool{false, true} {
		t.Run(fmt.Sprintf("a symlink over a file another link names, %v", linked), func(t *testing.T) {
			archive := symlinks2743(t, 1, one, "t", &tar.Header{Name: "m", Typeflag: tar.TypeSymlink, Linkname: "t", Mode: 0o777})
			_, _, err := extract2736(t, archive, "links.tar", 1<<30, true, func(dir string) {
				if err := os.WriteFile(filepath.Join(dir, "l"), []byte("x"), 0o644); err != nil {
					t.Fatal(err)
				}
				if !linked {
					return
				}
				if err := os.Link(filepath.Join(dir, "l"), filepath.Join(dir, "other")); err != nil {
					t.Skipf("no hard links here: %v", err)
				}
			}, entries2743(1, nil))
			if !linked {
				if err != nil {
					t.Fatalf("a symlink in place of a file and one more, within a limit of 1, failed: %v", err)
				}
				return
			}
			if !errors.Is(err, ErrMaxEntries) {
				t.Fatalf("a symlink in place of a linked file and one more, past a limit of 1, didn't fail "+
					"with ErrMaxEntries: %v", err)
			}
		})
	}
}

// TestExtract_WithNoEntryLimitEachEntryCountsABlock pins the #2757 review.
// On a filesystem with no fixed number of inodes (btrfs, NTFS), migrate
// sets no MaxEntries, and an empty file, or a hard link the filesystem
// makes, counted nothing against MaxBytes in blocks. So an archive of
// millions of empty entries, a few KiB of zstd, extracted unbounded, until
// the metadata they take filled the disk. With BlockSize set and no
// MaxEntries, every entry the extraction creates counts at least a block.
// Where MaxEntries bounds the entries, they count what they take, but a hard
// link, which creates no inode for MaxEntries to count, counts a block
// anyway (#2785).
func TestExtract_WithNoEntryLimitEachEntryCountsABlock(t *testing.T) {
	const mib = 1 << 20
	links := []entry2736{{name: "a.bin", size: 1}}
	for i := range 300 {
		links = append(links, entry2736{name: fmt.Sprintf("l%03d.bin", i), link: "a.bin"})
	}
	same := make([]entry2736, 300)
	for i := range same {
		same[i] = entry2736{name: "empty.bin"}
	}
	for _, tc := range []struct {
		name        string
		entries     []entry2736
		max         int64 // MaxEntries
		entryBlocks bool  // EntryBlocks
		fails       bool
	}{
		{"300 empty files past 1 MiB", files2743("", 300, 0), 0, false, true},
		{"300 empty files where MaxEntries bounds them", files2743("", 300, 0), 1000, false, false},
		// #2757 review, round 3: for a filesystem whose inodes aren't known
		// to be a fixed table, both bound them.
		{"300 empty files past 1 MiB with EntryBlocks", files2743("", 300, 0), 1000, true, true},
		{"300 hard links past 1 MiB", links, 0, false, true},
		{"300 hard links past 1 MiB where MaxEntries bounds the inodes", links, 1000, false, true},
		{"300 hard links past 1 MiB with EntryBlocks", links, 1000, true, true},
		{"an empty file rewritten 300 times", same, 0, false, replacedOverLimit2743() != nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var e *Extractor
			_, _, err := extract2736(t, tar2736(t, true, tc.entries...), "empty.tar.zst", mib, true, nil,
				func(x *Extractor) {
					e = x
					x.config.BlockSize, x.config.MaxEntries, x.config.EntryBlocks = 4096, tc.max, tc.entryBlocks
				})
			if !tc.fails {
				if err != nil {
					t.Fatalf("it failed: %v", err)
				}
				return
			}
			if !errors.Is(err, ErrMaxBytes) {
				t.Fatalf("%d entries that each take room on disk, past 1 MiB in 4 KiB blocks, didn't fail with "+
					"ErrMaxBytes: %v", len(tc.entries), err)
			}
			if e.written > mib {
				t.Errorf("it counted %d bytes written, past its %d-byte limit", e.written, mib)
			}
		})
	}
}

// TestExtract_AFileOverOneAnotherLinkNamesIsANewInode pins the #2757
// review. Since #2750 an entry replaces a regular file by removing it and
// creating another, so over a file another hard link names, the old inode
// stays with that link and the entry's is a new one. createRegularFile
// counted only a file at a path that held nothing, as when it truncated
// the file in place: an archive of a file, a hard link to it, and the file
// again created two inodes past a limit of one.
func TestExtract_AFileOverOneAnotherLinkNamesIsANewInode(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("a file's link count isn't read on Windows, whose filesystems have no fixed number of inodes")
	}
	entries := []entry2736{{name: "a.bin", size: 1}, {name: "l.bin", link: "a.bin"}, {name: "a.bin", size: 1}}
	for _, tc := range []struct {
		max   int64
		fails bool
	}{{1, true}, {2, false}} {
		t.Run(fmt.Sprintf("limit %d", tc.max), func(t *testing.T) {
			_, _, err := extract2736(t, tar2736(t, true, entries...), "entries.tar.zst", 1<<30, true, nil,
				entries2743(tc.max, nil))
			switch {
			case tc.fails && !errors.Is(err, ErrMaxEntries):
				t.Fatalf("a file, a hard link to it and the file again are two inodes, past %d, but it didn't fail "+
					"with ErrMaxEntries: %v", tc.max, err)
			case !tc.fails && err != nil:
				t.Fatalf("they are two inodes, within %d, and it failed: %v", tc.max, err)
			}
		})
	}
}
