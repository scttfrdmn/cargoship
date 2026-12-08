package cmd

import "testing"

// TestReadETag pins the ETag #1796's snapshot holds for the manifest object
// a read parsed: the listing's when the two are one ETag but for quotes, as
// manifest.ObjectStamp.SameObject compares them (#1796 review), and the
// read's otherwise, so the check at the write sees a rewrite between the
// read and the listing.
func TestReadETag(t *testing.T) {
	for _, tc := range []struct {
		name, listed, read, want string
	}{
		{"one ETag, both quoted", `"abc"`, `"abc"`, `"abc"`},
		{"one ETag, the read's unquoted", `"abc"`, "abc", `"abc"`},
		{"one ETag, the listing's unquoted", "abc", `"abc"`, "abc"},
		{"a rewrite between the read and the listing", `"new"`, `"old"`, `"old"`},
		{"a rewrite, the read's unquoted", `"new"`, "old", "old"},
		{"not in the listing", "", `"abc"`, `"abc"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := readETag(tc.listed, tc.read); got != tc.want {
				t.Errorf("readETag(%q, %q) = %q, want %q", tc.listed, tc.read, got, tc.want)
			}
		})
	}
}
