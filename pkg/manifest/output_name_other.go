//go:build !windows

package manifest

// SupersededDifference is how an older version's name and a newer one can
// differ and still be one file on a destination: the reason ErrSupersededNames
// and the restore summary give (#1043). Only Windows also drops a name's
// trailing dots and spaces (#1621 item 1).
const SupersededDifference = "case or Unicode normalization"

// rootName is the path the destination's os.Root opens for out, a path
// under destDir: out itself, as only Windows changes a path it opens (#1621
// item 1).
func rootName(_, out string) string {
	return out
}

// upcase is name as a destination that ignores case but not Unicode
// normalization compares it (upcases, #2192): here, an NTFS or exFAT volume
// mounted on Linux or macOS, or a share. Such a volume upcases a name by the
// table its formatter wrote, which only Windows can ask
// (output_name_windows.go), so here it is Unicode's simple uppercase mapping
// (simpleUpcase), a guess. Windows' tables leave some letters that mapping
// upcases as they are, ſ, ς, ı and µ among them (measured on windows-latest's
// NTFS, #2192; sameButCase, #1826 review round 2), so a restore of ſ.txt and
// s.txt is refused on such a volume, where both could be written. Each
// measured pair that volume opened as one file this maps to one key too: on
// those pairs the guess refuses more than it must and merges nothing.
func upcase(name string) string {
	return simpleUpcase(name)
}

// unwritableName is why the destination can't create out, the path under
// destDir a restore writes entryPath at, or nil: always nil, as only Windows
// refuses names a Linux or macOS source can hold (#2072).
func unwritableName(_, _, _ string, _ bool) error {
	return nil
}

// backslashUnwritable is the refusal of entryPath, a path a Linux or macOS
// source recorded, whose restored name holds a backslash, or nil: always
// nil, as only Windows reads a backslash as a separator (#2092 review, L1).
func backslashUnwritable(_ string, _ int, _ bool) error {
	return nil
}
