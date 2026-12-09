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
