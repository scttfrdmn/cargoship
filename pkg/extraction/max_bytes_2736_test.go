package extraction

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/klauspost/compress/zstd"
)

// zeros2736 reads as zero bytes, without end.
type zeros2736 struct{}

func (zeros2736) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}

// entry2736 is one entry of a test archive: a regular file of size zero
// bytes, a hard link to link, or a directory.
type entry2736 struct {
	name string
	size int64
	link string
	dir  bool
}

// tar2736 is a tar of entries, zstd-compressed when zst is set.
func tar2736(t *testing.T, zst bool, entries ...entry2736) []byte {
	t.Helper()
	var buf bytes.Buffer
	var w io.Writer = &buf
	var enc *zstd.Encoder
	if zst {
		var err error
		if enc, err = zstd.NewWriter(&buf, zstd.WithEncoderConcurrency(1)); err != nil {
			t.Fatal(err)
		}
		w = enc
	}
	tw := tar.NewWriter(w)
	for _, e := range entries {
		h := &tar.Header{Name: e.name, Mode: 0o644, Typeflag: tar.TypeReg, Size: e.size}
		if e.link != "" {
			h = &tar.Header{Name: e.name, Mode: 0o644, Typeflag: tar.TypeLink, Linkname: e.link}
		}
		if e.dir {
			h = &tar.Header{Name: e.name, Mode: 0o755, Typeflag: tar.TypeDir}
		}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if _, err := io.CopyN(tw, zeros2736{}, h.Size); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if enc != nil {
		if err := enc.Close(); err != nil {
			t.Fatal(err)
		}
	}
	return buf.Bytes()
}

// ustar2736 is a ustar header block for an entry of type typ and size
// bytes. archive/tar's Writer won't write a sparse file's PAX records, so
// sparseTar2736 builds its blocks by hand.
func ustar2736(name string, typ byte, size int64) []byte {
	b := make([]byte, 512)
	copy(b[0:100], name)
	copy(b[100:108], "0000644\x00")
	copy(b[108:116], "0000000\x00")
	copy(b[116:124], "0000000\x00")
	copy(b[124:136], fmt.Sprintf("%011o\x00", size))
	copy(b[136:148], "00000000000\x00")
	b[156] = typ
	copy(b[257:263], "ustar\x00")
	copy(b[263:265], "00")
	copy(b[148:156], "        ")
	sum := 0
	for _, c := range b {
		sum += int(c)
	}
	copy(b[148:156], fmt.Sprintf("%06o\x00 ", sum))
	return b
}

// paxRecord2736 is the PAX record k=v, its length counting itself.
func paxRecord2736(k, v string) string {
	rec := " " + k + "=" + v + "\n"
	n := len(rec) + 1
	for len(strconv.Itoa(n))+len(rec) != n {
		n = len(strconv.Itoa(n)) + len(rec)
	}
	return strconv.Itoa(n) + rec
}

// pad2736 pads b to a whole tar block.
func pad2736(b *bytes.Buffer) {
	if r := b.Len() % 512; r != 0 {
		b.Write(make([]byte, 512-r))
	}
}

// sparseTar2736 is a tar of one sparse file, name, of size bytes, as GNU
// tar's PAX format 0.1 writes one: its only data is its last byte, 'x', so
// the archive is 3 KiB however large size is.
func sparseTar2736(name string, size int64) []byte {
	var records string
	for _, kv := range [][2]string{
		{"GNU.sparse.major", "0"}, {"GNU.sparse.minor", "1"}, {"GNU.sparse.name", name},
		{"GNU.sparse.size", strconv.FormatInt(size, 10)}, {"GNU.sparse.numblocks", "1"},
		{"GNU.sparse.map", fmt.Sprintf("%d,1", size-1)},
	} {
		records += paxRecord2736(kv[0], kv[1])
	}
	var b bytes.Buffer
	b.Write(ustar2736("PaxHeaders.0/"+name, tar.TypeXHeader, int64(len(records))))
	b.WriteString(records)
	pad2736(&b)
	b.Write(ustar2736("GNUSparseFile.0/"+name, tar.TypeReg, 1))
	b.WriteByte('x')
	pad2736(&b)
	b.Write(make([]byte, 1024))
	return b.Bytes()
}

// extract2736 extracts archive, stored at key, into a new directory with
// limit as MaxBytes. before, if set, runs on the directory first, and set on
// the extractor. It returns the directory.
func extract2736(t *testing.T, archive []byte, key string, limit int64, overwrite bool,
	before func(dir string), set func(*Extractor)) (string, *ExtractionStats, error) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "out")
	if before != nil {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		before(dir)
	}
	e, err := NewExtractor(&ExtractorConfig{S3Client: &mockS3Client{body: io.NopCloser(bytes.NewReader(archive))},
		Bucket: "b", Key: key, OutputDir: dir, OverwriteExisting: overwrite, MaxBytes: limit})
	if err != nil {
		t.Fatal(err)
	}
	if set != nil {
		set(e)
	}
	stats, err := e.Extract(context.Background())
	return dir, stats, err
}

// written2736 is the size of every regular file under dir.
func written2736(t *testing.T, dir string) int64 {
	t.Helper()
	var n int64
	err := filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Type().IsRegular() {
			fi, err := d.Info()
			if err != nil {
				return err
			}
			n += fi.Size()
		}
		return nil
	})
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	return n
}

// dirs2736 is n entries of the same directory.
func dirs2736(n int) []entry2736 {
	entries := make([]entry2736, n)
	for i := range entries {
		entries[i] = entry2736{name: "d/", dir: true}
	}
	return entries
}

// noLink2736 makes an extractor copy each hard link, as it does on a
// filesystem without them.
func noLink2736(e *Extractor) {
	e.link = func(*os.Root, string, string) error { return errors.New("cargoship-test 2736: no hard links here") }
}

// TestExtract_AnArchivePastMaxBytesFails pins #2736. An archive a user
// migrates is a third party's, and no manifest records what it decodes to:
// a few KiB of zstd decoded to 64 MiB, all written to the temp dir, so a
// small archive could fill the disk. With MaxBytes set, an extraction that
// would decode, or write, more fails with ErrMaxBytes, naming the archive
// and the limit, before it writes past the limit.
func TestExtract_AnArchivePastMaxBytesFails(t *testing.T) {
	const mib = 1 << 20
	bomb := entry2736{name: "a.bin", size: 64 * mib}
	var many []entry2736
	for i := range 12 {
		many = append(many, entry2736{name: fmt.Sprintf("d/f%02d.bin", i), size: mib / 4})
	}
	existing := func(dir string) {
		if err := os.WriteFile(filepath.Join(dir, "a.bin"), []byte("kept"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	linked := []entry2736{{name: "a.bin", size: 768 << 10}, {name: "b.bin", link: "a.bin"}, {name: "c.bin", link: "a.bin"}}
	headers := dirs2736(8192) // 4 MiB of headers that extract one directory

	tests := []struct {
		name      string
		archive   []byte
		key       string
		limit     int64
		overwrite bool
		before    func(string)
		set       func(*Extractor)
		wantLeft  int64 // the most the failed extraction may leave written
		decode    bool  // the decode limit trips, not the byte limit
	}{
		{name: "a member larger than the limit", archive: tar2736(t, true, bomb), key: "bomb.tar.zst",
			limit: mib, overwrite: true},
		{name: "members that together pass it", archive: tar2736(t, true, many...), key: "many.tar.zst",
			limit: mib, overwrite: true, wantLeft: mib},
		{name: "a member it skips", archive: tar2736(t, true, bomb), key: "skipped.tar.zst",
			limit: mib, before: existing, wantLeft: int64(len("kept")), decode: true},
		{name: "a bomb of headers", archive: tar2736(t, true, headers...), key: "headers.tar.zst",
			limit: mib, overwrite: true, decode: true},
		{name: "a sparse member", archive: sparseTar2736("sparse.bin", 64*mib), key: "sparse.tar",
			limit: mib, overwrite: true},
		{name: "hard links it copies", archive: tar2736(t, true, linked...), key: "linked.tar.zst",
			limit: 2 * mib, overwrite: true, set: noLink2736, wantLeft: 2 * mib},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Logf("the archive is %d bytes", len(tc.archive))
			dir, stats, err := extract2736(t, tc.archive, tc.key, tc.limit, tc.overwrite, tc.before, tc.set)
			left := written2736(t, dir)
			if err == nil {
				t.Fatalf("a %d-byte archive extracted %d bytes past a %d-byte limit: %+v", len(tc.archive), left, tc.limit, stats)
			}
			// #2744 review: the error says which limit tripped.
			want, says := ErrMaxBytes, "the extraction's byte limit"
			if tc.decode {
				want, says = ErrDecodeLimit, "the extraction's decode limit"
			}
			if !errors.Is(err, want) || !strings.Contains(err.Error(), says) {
				t.Errorf("the error isn't %q: %v", says, err)
			}
			for _, want := range []string{tc.key, strconv.FormatInt(tc.limit, 10)} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("the error doesn't name %q: %v", want, err)
				}
			}
			if left > tc.wantLeft {
				t.Errorf("the extraction wrote %d bytes before it failed, more than %d", left, tc.wantLeft)
			}
		})
	}
}

// TestExtract_AnArchiveWithinMaxBytesExtracts: an archive that decodes to
// MaxBytes and writes no more extracts as it did, as does any archive with
// MaxBytes 0, and one of many small files whose headers take more than they
// hold. A negative MaxBytes is refused.
func TestExtract_AnArchiveWithinMaxBytesExtracts(t *testing.T) {
	archive := tar2736(t, false, entry2736{name: "a.bin", size: 256 << 10}, entry2736{name: "d/b.bin", size: 256 << 10},
		entry2736{name: "d/c.bin", size: 100})
	want := int64(512<<10 + 100)

	for _, limit := range []int64{int64(len(archive)), 0} {
		t.Run(fmt.Sprintf("a limit of %d", limit), func(t *testing.T) {
			dir, stats, err := extract2736(t, archive, "a.tar", limit, true, nil, nil)
			if err != nil {
				t.Fatalf("a %d-byte archive didn't extract with a limit of %d: %v", len(archive), limit, err)
			}
			if stats.FilesExtracted != 3 || stats.BytesExtracted != want || written2736(t, dir) != want {
				t.Errorf("extracted %d files of %d bytes (%d on disk), want 3 of %d", stats.FilesExtracted,
					stats.BytesExtracted, written2736(t, dir), want)
			}
		})
	}

	// #2744 review: the tar stream of many small files is mostly headers
	// and padding, more than the bytes the files hold. Decoded against the
	// byte limit, 4,000 files of 100 bytes, 400 KB, failed a 512 KiB limit;
	// a million of them failed 810 MB.
	t.Run("many small files", func(t *testing.T) {
		var small []entry2736
		for i := range 4000 {
			name := fmt.Sprintf("d/f%04d.txt", i)
			if i%2 == 0 { // a name too long for a ustar header, so a PAX header goes ahead of it
				name = fmt.Sprintf("d/%s%04d.txt", strings.Repeat("n", 110), i)
			}
			small = append(small, entry2736{name: name, size: 100})
		}
		archive := tar2736(t, true, small...)
		dir, stats, err := extract2736(t, archive, "small.tar.zst", 512<<10, true, nil, nil)
		if err != nil {
			t.Fatalf("4000 files of 100 bytes didn't extract with a 512 KiB limit: %v", err)
		}
		if stats.FilesExtracted != 4000 || written2736(t, dir) != 400_000 {
			t.Errorf("extracted %d files of %d bytes, want 4000 of 400000", stats.FilesExtracted, written2736(t, dir))
		}
	})

	// The decode limit of an archive that extracts nothing but a directory
	// is the byte limit plus 1 MiB: it extracts at that, and fails a byte
	// past it.
	t.Run("headers at the decode limit", func(t *testing.T) {
		headers := tar2736(t, false, dirs2736(4096)...)
		limit := int64(len(headers)) - 1<<20
		if _, _, err := extract2736(t, headers, "headers.tar", limit, true, nil, nil); err != nil {
			t.Errorf("%d bytes of headers didn't extract with a limit of %d: %v", len(headers), limit, err)
		}
		_, _, err := extract2736(t, headers, "headers.tar", limit-1, true, nil, nil)
		if !errors.Is(err, ErrDecodeLimit) {
			t.Errorf("%d bytes of headers, one past the decode limit: %v", len(headers), err)
		}
	})

	t.Run("a sparse member within it", func(t *testing.T) {
		dir, _, err := extract2736(t, sparseTar2736("sparse.bin", 256<<10), "sparse.tar", 256<<10, true, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		got, err := os.ReadFile(filepath.Join(dir, "sparse.bin"))
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 256<<10 || got[len(got)-1] != 'x' || bytes.Count(got, []byte{0}) != len(got)-1 {
			t.Errorf("the sparse file extracted as %d bytes", len(got))
		}
	})

	t.Run("hard links it makes", func(t *testing.T) {
		linked := tar2736(t, true, entry2736{name: "a.bin", size: 768 << 10}, entry2736{name: "b.bin", link: "a.bin"},
			entry2736{name: "c.bin", link: "a.bin"})
		if _, _, err := extract2736(t, linked, "linked.tar.zst", 1<<20, true, nil, nil); err != nil {
			t.Errorf("a hard link the filesystem made counted against the limit: %v", err)
		}
	})

	t.Run("a negative limit", func(t *testing.T) {
		_, err := NewExtractor(&ExtractorConfig{S3Client: &mockS3Client{}, Bucket: "b", Key: "a.tar", OutputDir: t.TempDir(),
			MaxBytes: -1})
		if err == nil || !strings.Contains(err.Error(), "MaxBytes") {
			t.Errorf("a negative MaxBytes: %v", err)
		}
	})
}

// TestExtract_AnEntryThatReplacesAFileIsCreditedBack pins the #2744
// review's second finding. An entry that overwrites a regular file was
// charged in full, with no credit for the bytes it replaces, so an appended
// tar (tar -r, tar -u) holding data.bin twice failed when the two versions
// together passed the limit, though one is all the extraction leaves. A
// hard link that replaces a file gives back its bytes too, but only where
// the file had no other link, since removing one that has frees nothing.
func TestExtract_AnEntryThatReplacesAFileIsCreditedBack(t *testing.T) {
	const mib = 1 << 20

	t.Run("a file appended twice", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("a file's link count isn't read on Windows, so a file an entry replaces isn't credited (#2750 review)")
		}
		archive := tar2736(t, true, entry2736{name: "data.bin", size: 4 * mib}, entry2736{name: "data.bin", size: 3 * mib})
		dir, stats, err := extract2736(t, archive, "appended.tar.zst", 5*mib, true, nil, nil)
		if err != nil {
			t.Fatalf("an appended tar whose last data.bin fits a 5 MiB limit failed: %v", err)
		}
		if got := written2736(t, dir); got != 3*mib || stats.FilesExtracted != 2 {
			t.Errorf("extracted %d entries, leaving %d bytes, want 2 leaving %d", stats.FilesExtracted, got, 3*mib)
		}
	})

	// #2744 review, round 2: the decode limit's credit for replaced files is
	// at most MaxBytes in all, so an archive that rewrites one name over and
	// over stops after decoding about twice MaxBytes. Uncapped, a million
	// copies of data.bin each about MaxBytes passed both limits, and decoded
	// and rewrote for hours.
	t.Run("a name rewritten over and over", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("a file's link count isn't read on Windows, so a file an entry replaces isn't credited (#2750 review)")
		}
		const limit = mib + mib/9 // data.bin is 90% of it
		var copies []entry2736
		for range 40 {
			copies = append(copies, entry2736{name: "data.bin", size: mib})
		}
		var e *Extractor
		_, _, err := extract2736(t, tar2736(t, true, copies...), "rewritten.tar.zst", limit, true, nil,
			func(x *Extractor) { e = x })
		if !errors.Is(err, ErrDecodeLimit) {
			t.Fatalf("40 copies of a 1 MiB data.bin didn't fail the decode limit: %v", err)
		}
		if most := 2*limit + int64(e.extracted)*entryAllowance + decodeFloor; e.decode.read > most {
			t.Errorf("the extraction decoded %d bytes before it failed, more than %d", e.decode.read, most)
		}
		t.Logf("it decoded %d bytes, %d copies: %v", e.decode.read, e.extracted, err)
	})

	t.Run("a file appended three times", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("a file's link count isn't read on Windows, so a file an entry replaces isn't credited (#2750 review)")
		}
		archive := tar2736(t, true, entry2736{name: "data.bin", size: 4 * mib}, entry2736{name: "data.bin", size: 4 * mib},
			entry2736{name: "data.bin", size: 4 * mib})
		_, _, err := extract2736(t, archive, "appended3.tar.zst", 5*mib, true, nil, nil)
		if !errors.Is(err, ErrDecodeLimit) {
			t.Fatalf("12 MiB of data.bin past 11 MiB, twice the 5 MiB limit and 1 MiB, didn't fail the decode limit: %v", err)
		}
		for _, want := range []string{"of the files they replaced", "count for at most the byte limit"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("the error doesn't say %q: %v", want, err)
			}
		}
	})

	t.Run("a hard link over a file", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("a file's link count isn't read on Windows, so the hard link isn't credited")
		}
		archive := tar2736(t, true, entry2736{name: "b.bin", size: mib}, entry2736{name: "a.bin", size: 4 * mib},
			entry2736{name: "a.bin", link: "b.bin"}, entry2736{name: "c.bin", size: 4 * mib})
		if _, _, err := extract2736(t, archive, "relinked.tar.zst", 6*mib, true, nil, nil); err != nil {
			t.Errorf("a hard link that replaced a 4 MiB file wasn't credited: %v", err)
		}
	})

	t.Run("a hard link over a file another links to", func(t *testing.T) {
		archive := tar2736(t, true, entry2736{name: "a.bin", size: 4 * mib}, entry2736{name: "b.bin", link: "a.bin"},
			entry2736{name: "b.bin", link: "a.bin"}, entry2736{name: "c.bin", size: 4 * mib})
		_, _, err := extract2736(t, archive, "linked-twice.tar.zst", 6*mib, true, nil, nil)
		if !errors.Is(err, ErrMaxBytes) {
			t.Errorf("removing a link whose file another names was credited, so 8 MiB fit 6: %v", err)
		}
	})
}
