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
// relative or unclean holds the paths the scanner walked under it. A root
// judged a Windows one (windowsRoot) makes `\` a separator in each path, and
// so does a path judged one itself (windowsPath): a Windows writer's relative
// root, such as "data", says nothing of its OS, but its files' paths do,
// "data\x.txt" (#1785).
func FilesOutsideRoot(sourcePath string, files []FileEntry) OutsideRoot {
	if sourcePath == "" {
		return OutsideRoot{}
	}
	win := windowsRoot(sourcePath)
	root, winRoot := cleanSlash(win, sourcePath), cleanSlash(true, sourcePath)
	out := OutsideRoot{SourcePath: sourcePath}
	for _, f := range files {
		if f.S3Key == "" {
			continue // never stored, so never restored (#902)
		}
		r, w := root, win
		if !w && windowsPath(f.Path) {
			r, w = winRoot, true
		}
		if underRoot(r, cleanSlash(w, f.Path)) {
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
//
// A UNC path keeps its two leading slashes, which path.Clean would make one:
// it isn't the POSIX path /srv/share (#1785). A Windows writer recorded one
// as `\\srv\share` before v0.45.0 and as `//srv/share` since (#1047), so
// exactly two leading slashes are a UNC path on any OS, whatever win says
// (#1833 review). A POSIX writer's root is absolute and clean
// (filepath.Abs), so it never starts with "//", and "///srv" is /srv.
func cleanSlash(win bool, p string) string {
	if win {
		p = strings.ReplaceAll(p, `\`, "/")
	} else {
		p = filepath.ToSlash(p)
	}
	unc := strings.HasPrefix(p, "//") && !strings.HasPrefix(p, "///")
	p = path.Clean(p)
	if unc {
		p = "/" + p
	}
	return p
}

// windowsRoot reports whether a source root is a Windows one, whose `\` is a
// separator on any OS: an absolute Windows path (windowsSourcePath), a
// drive-relative one ("C:foo"), or one judged so by windowsPath, as `.\data`
// or "data\" (#1785).
func windowsRoot(p string) bool {
	return windowsSourcePath(p) || hasDrive(p) || windowsPath(p)
}

// windowsPath reports whether p is spelled as only a Windows writer spells a
// path: with `\` and no "/" (#1785). A POSIX name may hold a `\`, but the
// scanner records a path under its root with "/" on a POSIX writer, so only a
// name at the top of a relative root is read wrong, and only when its `\`
// moves it in or out of the root.
func windowsPath(p string) bool {
	return strings.Contains(p, `\`) && !strings.Contains(p, "/")
}

// underRoot reports whether p is root or under it, both in cleanSlash form.
// A root of "." holds every relative path that doesn't leave it, and a root
// of "/" every absolute one but a UNC path.
func underRoot(root, p string) bool {
	switch root {
	case ".":
		return !path.IsAbs(p) && p != ".." && !strings.HasPrefix(p, "../")
	case "/":
		return path.IsAbs(p) && !strings.HasPrefix(p, "//")
	}
	return p == root || strings.HasPrefix(p, root+"/")
}
