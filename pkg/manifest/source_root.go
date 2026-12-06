package manifest

import (
	"path/filepath"
	"strings"
)

// OutsideRoot is the files of a manifest that aren't under the source root
// it records: the root, how many, and the first of them in path order.
type OutsideRoot struct {
	SourcePath string
	Files      int
	First      string
}

// OutsideSourceRoot returns the stored files of m that aren't under the
// source root (SourcePath) it records, which a restore writes under their
// whole path (#1713 review). Its Files is 0 when every file is under it, or
// m records no root.
//
// The scanner records each file's path under the root it walks, so one
// upload's files are always under its root, and so are a chain's when its
// versions share one. Files outside it are what's left of a chain whose
// versions were uploaded from different directories once it is merged into
// one manifest, as a prune that compacts it does: MixedSourceRoots sees one
// version then. Paths are compared as restore lays them out
// (SelectiveExtractor.relativeEntryPath): in slash form, with a Windows
// source's `\` a separator too.
func OutsideSourceRoot(m *Manifest) OutsideRoot {
	if m == nil || m.SourcePath == "" {
		return OutsideRoot{}
	}
	win := windowsSourcePath(m.SourcePath)
	slash := func(p string) string {
		if win {
			return strings.ReplaceAll(p, `\`, "/")
		}
		return filepath.ToSlash(p)
	}
	root := slash(m.SourcePath)
	out := OutsideRoot{SourcePath: m.SourcePath}
	for _, f := range m.Files {
		if f.S3Key == "" {
			continue // never stored, so never restored (#902)
		}
		e := slash(f.Path)
		if RelativeToSource(root, e) != e || e == strings.TrimRight(root, "/") {
			continue
		}
		out.Files++
		if out.First == "" || f.Path < out.First {
			out.First = f.Path
		}
	}
	return out
}
