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
