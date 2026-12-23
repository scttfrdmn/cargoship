package extraction

import (
	"archive/tar"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

// TestExtract_AnEntryOverAHardLinkLeavesTheFileItLinksTo pins #2749. A
// regular entry over a path an earlier entry made a hard link was written
// into the inode the link shares: Create truncates, it doesn't replace. So
// an appended tar (tar -r, tar -u) of a.bin, b.bin as a hard link to it,
// then a new b.bin rewrote a.bin too, and migrate --delete-original then
// deleted the only copy of a.bin's bytes. The existing entry is removed
// first now, as GNU tar and bsdtar do, so a.bin keeps its own.
func TestExtract_AnEntryOverAHardLinkLeavesTheFileItLinksTo(t *testing.T) {
	type entry = struct {
		hdr  tar.Header
		body string
	}
	original := entry{tar.Header{Name: "a.bin", Typeflag: tar.TypeReg, Mode: 0o644}, "cargoship-test 2749 a.bin's own bytes"}
	link := entry{tar.Header{Name: "b.bin", Typeflag: tar.TypeLink, Linkname: "a.bin", Mode: 0o644}, ""}
	newer := entry{tar.Header{Name: "b.bin", Typeflag: tar.TypeReg, Mode: 0o644}, "cargoship-test 2749 b.bin, appended"}

	for _, tc := range []struct {
		name    string
		entries []entry
	}{
		{"a new file over the link", []entry{original, link, newer}},
		// The file's own name, rewritten, mustn't change the link's either.
		{"a new file over the linked file", []entry{original, link, {tar.Header{Name: "a.bin", Typeflag: tar.TypeReg,
			Mode: 0o644}, "cargoship-test 2749 a.bin, appended"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if _, err := extractEntries(t, dir, true, tc.entries); err != nil {
				t.Fatal(err)
			}
			// What each name holds is the last entry that named it, or,
			// for the one an entry replaced the other under, its own.
			want := map[string]string{"a.bin": original.body, "b.bin": original.body}
			last := tc.entries[len(tc.entries)-1]
			want[last.hdr.Name] = last.body
			for name, body := range want {
				got, err := os.ReadFile(filepath.Join(dir, name))
				if err != nil {
					t.Fatal(err)
				}
				if string(got) != body {
					t.Errorf("%s holds %q, want %q", name, got, body)
				}
			}
		})
	}

	// A file over a file, with no link, is replaced as before.
	t.Run("a new file over a file", func(t *testing.T) {
		dir := t.TempDir()
		if _, err := extractEntries(t, dir, true, []entry{original, {tar.Header{Name: "a.bin", Typeflag: tar.TypeReg,
			Mode: 0o644}, "short"}}); err != nil {
			t.Fatal(err)
		}
		if got, _ := os.ReadFile(filepath.Join(dir, "a.bin")); string(got) != "short" {
			t.Errorf("a.bin holds %q, want %q", got, "short")
		}
	})
}

// TestExtract_AFileAnEntryReplacesIsCreditedOnlyAsItsSoleLink pins the
// #2750 review. An entry now removes the file at its path, where Create
// truncated it, and removing a file frees its bytes only where no other
// hard link names it. createRegularFile still gave the replaced file's
// bytes back to the write limit as truncating freed them, so an entry over
// a file another link kept wrote past MaxBytes: here, 8 MiB new on disk
// within a limit of 6. It gives them back now only where the file is its
// sole link, as createHardLink does. #2757 review, round 4: and only for a
// file of the extraction's own, which it counted: a.bin already in OutputDir
// gives back nothing, its sole link or not (credit), and the extraction of
// one of its own over its sole link is given back
// (TestExtract_AReplacedEntryGivesBackWhatTheExtractionChargedIt).
func TestExtract_AFileAnEntryReplacesIsCreditedOnlyAsItsSoleLink(t *testing.T) {
	const mib = 1 << 20
	archive := tar2736(t, true, entry2736{name: "a.bin", size: 4 * mib}, entry2736{name: "c.bin", size: 4 * mib})
	for _, linked := range []bool{false, true} {
		t.Run(fmt.Sprintf("another link %v", linked), func(t *testing.T) {
			_, _, err := extract2736(t, archive, "replaced.tar.zst", 6*mib, true, func(dir string) {
				if err := os.WriteFile(filepath.Join(dir, "a.bin"), make([]byte, 4*mib), 0o644); err != nil {
					t.Fatal(err)
				}
				if !linked {
					return
				}
				if err := os.Link(filepath.Join(dir, "a.bin"), filepath.Join(dir, "kept.bin")); err != nil {
					t.Skipf("no hard links here: %v", err)
				}
			}, nil)
			if !linked {
				if !errors.Is(err, ErrMaxBytes) {
					t.Fatalf("the a.bin already in OutputDir, which the extraction never counted, was given back, so 8 MiB "+
						"fit 6: %v", err)
				}
				return
			}
			if !errors.Is(err, ErrMaxBytes) {
				t.Fatalf("the 4 MiB a.bin that kept.bin still names was credited, so 8 MiB new on disk fit 6: %v", err)
			}
		})
	}
}
