//go:build !windows

package manifest

// rootName is the path the destination's os.Root opens for out, a path
// under destDir: out itself, as only Windows changes a path it opens (#1621
// item 1).
func rootName(_, out string) string {
	return out
}
