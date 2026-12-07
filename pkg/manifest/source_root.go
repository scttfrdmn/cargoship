package manifest

import (
	"path"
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
// version then.
func OutsideSourceRoot(m *Manifest) OutsideRoot {
	if m == nil {
		return OutsideRoot{}
	}
	return FilesOutsideRoot(m.SourcePath, m.Files)
}

// FilesOutsideRoot is OutsideSourceRoot for files, chosen from a manifest
// whose source root is sourcePath: the stored ones that aren't under it. A
// reader that writes some of a version's files checks the ones it writes
// (#1735 review).
//
// Paths are compared in clean slash form (cleanSlash), so a root recorded
// relative or unclean holds the paths the scanner walked under it.
func FilesOutsideRoot(sourcePath string, files []FileEntry) OutsideRoot {
	if sourcePath == "" {
		return OutsideRoot{}
	}
	win := windowsSourcePath(sourcePath)
	root := cleanSlash(win, sourcePath)
	out := OutsideRoot{SourcePath: sourcePath}
	for _, f := range files {
		if f.S3Key == "" {
			continue // never stored, so never restored (#902)
		}
		if underRoot(root, cleanSlash(win, f.Path)) {
			continue
		}
		out.Files++
		if out.First == "" || f.Path < out.First {
			out.First = f.Path
		}
	}
	return out
}

// cleanSlash is p, a source root or a path under one, in clean slash form,
// for comparing the two: slashed as restore slashes it
// (SelectiveExtractor.relativeEntryPath), with a Windows source's (win) `\`
// a separator on any OS, then cleaned. A root recorded relative or unclean,
// as `ghostship run ./my-data` records "./my-data" with files under
// "my-data/", or "/srv/./data" with files under "/srv/data/", is then equal
// to the paths walked under it (#1735 review).
func cleanSlash(win bool, p string) string {
	if win {
		p = strings.ReplaceAll(p, `\`, "/")
	} else {
		p = filepath.ToSlash(p)
	}
	return path.Clean(p)
}

// underRoot reports whether p is root or under it, both in cleanSlash form.
// A root of "." holds every relative path that doesn't leave it.
func underRoot(root, p string) bool {
	switch root {
	case ".":
		return !path.IsAbs(p) && p != ".." && !strings.HasPrefix(p, "../")
	case "/":
		return path.IsAbs(p)
	}
	return p == root || strings.HasPrefix(p, root+"/")
}
