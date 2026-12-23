package extraction

import (
	"archive/tar"
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// TestExtract_AReplacedEntryGivesBackWhatTheExtractionChargedIt pins the
// #2757 review, round 4, finding 1. credit gave back, for each entry an
// entry replaces, what that entry would cost: a symlink already in
// OutputDir, or a file there, with OverwriteExisting, which the extraction
// never charged, and a hard link's file its blocks, though the link was
// charged cost(0). So an archive that replaced what was there wrote past
// MaxBytes. Each path's charge is recorded as the extraction made it, and a
// replaced entry gives back only that: one already there gives back nothing.
func TestExtract_AReplacedEntryGivesBackWhatTheExtractionChargedIt(t *testing.T) {
	const block = 4 << 10
	t.Run("a symlink already in OutputDir", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("making a symlink needs a privilege on Windows")
		}
		var buf bytes.Buffer
		tw := tar.NewWriter(&buf)
		for _, h := range []*tar.Header{
			{Name: "s", Typeflag: tar.TypeSymlink, Linkname: "x", Mode: 0o777},
			{Name: "g.bin", Typeflag: tar.TypeReg, Size: 2 * block, Mode: 0o644},
		} {
			if err := tw.WriteHeader(h); err != nil {
				t.Fatal(err)
			}
			if _, err := tw.Write(make([]byte, h.Size)); err != nil {
				t.Fatal(err)
			}
		}
		if err := tw.Close(); err != nil {
			t.Fatal(err)
		}
		// s takes a block, and g.bin two: past the two blocks MaxBytes
		// allows, unless the symlink already at s is given back.
		_, _, err := extract2736(t, buf.Bytes(), "symlink.tar", 2*block, true, func(dir string) {
			if err := os.Symlink(strings.Repeat("t", 100), filepath.Join(dir, "s")); err != nil {
				t.Fatal(err)
			}
		}, blocks2743(block))
		if !errors.Is(err, ErrMaxBytes) {
			t.Errorf("a symlink already in OutputDir was given back, which the extraction never charged: %v", err)
		}
	})
	t.Run("a file already in OutputDir", func(t *testing.T) {
		archive := tar2736(t, false, entry2736{name: "f.bin", size: 1}, entry2736{name: "g.bin", size: 2 * block})
		_, _, err := extract2736(t, archive, "file.tar", 2*block, true, func(dir string) {
			if err := os.WriteFile(filepath.Join(dir, "f.bin"), make([]byte, 2*block), 0o600); err != nil {
				t.Fatal(err)
			}
		}, blocks2743(block))
		if !errors.Is(err, ErrMaxBytes) {
			t.Errorf("a file already in OutputDir was given back, which the extraction never charged: %v", err)
		}
	})
	t.Run("a hard link, once the file's other name is replaced", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("a file's link count isn't read on Windows, so a file an entry replaces isn't credited (#2750 review)")
		}
		// a.bin two blocks, b.bin a link (a block, with no MaxEntries),
		// a.bin again (a block: b.bin keeps the first, so nothing back),
		// b.bin again (a block, less b.bin's charge, a block), c.bin two
		// blocks: six blocks. Given back the first a.bin's two blocks for
		// b.bin, it was five.
		archive := tar2736(t, false, entry2736{name: "a.bin", size: 2 * block}, entry2736{name: "b.bin", link: "a.bin"},
			entry2736{name: "a.bin", size: 1}, entry2736{name: "b.bin", size: 1}, entry2736{name: "c.bin", size: 2 * block})
		_, _, err := extract2736(t, archive, "relinked.tar", 5*block, true, nil, blocks2743(block))
		if !errors.Is(err, ErrMaxBytes) {
			t.Errorf("a hard link replaced was given back its file's blocks, not its own charge: %v", err)
		}
		if _, _, err := extract2736(t, archive, "relinked.tar", 6*block, true, nil, blocks2743(block)); err != nil {
			t.Errorf("six blocks didn't fit six: %v", err)
		}
	})
	t.Run("an entry of the extraction's own, replaced", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("a file's link count isn't read on Windows, so a file an entry replaces isn't credited (#2750 review)")
		}
		archive := tar2736(t, false, entry2736{name: "f.bin", size: 2 * block}, entry2736{name: "f.bin", size: 1},
			entry2736{name: "g.bin", size: block})
		if _, _, err := extract2736(t, archive, "own.tar", 2*block, true, nil, blocks2743(block)); err != nil {
			t.Errorf("an entry of its own that a later one replaced wasn't given back: %v", err)
		}
	})
}

// TestExtract_ChargesStopAtTheirKeysBound pins the #2757 review, round 5.
// The charges credit gives back were bounded only by count, 1,048,576, and
// keyed by the full path, which may be 4 KiB, so an archive that
// overwrites could grow them to about 4 GiB, where the comment promised
// about 100 MiB. Past maxChargeKeyBytes of paths, here lowered to 12, an
// entry's charge isn't recorded, and a later entry that replaces it gives
// back nothing, which errs toward refusing the archive. One recorded
// within the bound still gives back what it was charged.
func TestExtract_ChargesStopAtTheirKeysBound(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("a file's link count isn't read on Windows, so a file an entry replaces isn't credited (#2750 review)")
	}
	const block = 4 << 10
	for _, tc := range []struct {
		name    string
		again   string // the path a last entry of 1 byte replaces
		wantErr error
	}{
		// f1.bin two blocks, f2.bin one, f3.bin two: five, the limit; the
		// keys of f1.bin and f2.bin are the 12 bytes the bound allows.
		{name: "an entry past the bound", again: "f3.bin", wantErr: ErrMaxBytes},
		{name: "an entry within the bound", again: "f1.bin"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			archive := tar2736(t, false, entry2736{name: "f1.bin", size: 2 * block}, entry2736{name: "f2.bin", size: 1},
				entry2736{name: "f3.bin", size: 2 * block}, entry2736{name: tc.again, size: 1})
			var ex *Extractor
			_, _, err := extract2736(t, archive, "bound.tar", 5*block, true, nil, func(e *Extractor) {
				blocks2743(block)(e)
				e.chargeKeyCap, ex = 12, e
			})
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("replacing %s: got %v, want %v", tc.again, err, tc.wantErr)
			}
			if _, ok := ex.charges["f3.bin"]; ok {
				t.Errorf("f3.bin's charge was recorded past the bound: %v", ex.charges)
			}
			if ex.chargeKeys > 12 {
				t.Errorf("the charges hold %d bytes of paths, past the 12 the bound allows", ex.chargeKeys)
			}
		})
	}
}
