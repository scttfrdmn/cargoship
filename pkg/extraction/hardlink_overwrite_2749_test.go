package extraction

import (
	"archive/tar"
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
