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
// "data\x.txt" (#1785). Restore judges a path so too (pathReading). So do
// they of a root spelled as a UNC path (uncRoot). Files are taken for the
// whole version; SelectionOutsideRoot checks some of a version's files.
func FilesOutsideRoot(sourcePath string, files []FileEntry) OutsideRoot {
	return filesOutside(readingOf(sourcePath, files), files)
}

// SelectionOutsideRoot is FilesOutsideRoot for files, some of m's: each is
// read as restore reads it, by the whole version (#1886 review round 2).
func SelectionOutsideRoot(m *Manifest, files []FileEntry) OutsideRoot {
	return filesOutside(readingOf(m.SourcePath, m.Files), files)
}

// filesOutside is FilesOutsideRoot for files of a version whose paths are
// read as rd reads them.
func filesOutside(rd pathReading, files []FileEntry) OutsideRoot {
	sourcePath := rd.root
	if sourcePath == "" {
		return OutsideRoot{}
	}
	unc := uncRoot(sourcePath, files)
	root, winRoot := cleanUNC(slashed(false, sourcePath), unc), cleanUNC(slashed(true, sourcePath), unc)
	out := OutsideRoot{SourcePath: sourcePath}
	for _, f := range files {
		if f.S3Key == "" {
			continue // never stored, so never restored (#902)
		}
		r, w := root, rd.windowsFile(f.Path)
		if w {
			r = winRoot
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
// A path spelled as a UNC one, with exactly two leading slashes, keeps
// them, which path.Clean would make one: `//srv/share/x` isn't the POSIX
// path /srv/share/x (#1785). A Windows writer records a UNC root's files so,
// as `\\srv\share\x` before v0.45.0 and as `//srv/share/x` since (#1047),
// and a POSIX scanner records its files cleaned. A root is judged by its
// files too (uncRoot), since a POSIX root may be spelled so.
func cleanSlash(win bool, p string) string {
	return cleanUNC(slashed(win, p), true)
}

// slashed is p with "/" for its separators: a Windows path's (win) `\` on
// any OS, and otherwise the OS's own, as filepath.ToSlash slashes them.
func slashed(win bool, p string) string {
	if win {
		return strings.ReplaceAll(p, `\`, "/")
	}
	return filepath.ToSlash(p)
}

// uncSpelled reports whether p, slashed, starts with exactly two slashes,
// as a UNC path does. "///srv" is /srv.
func uncSpelled(p string) bool {
	return strings.HasPrefix(p, "//") && !strings.HasPrefix(p, "///")
}

// cleanUNC is p, slashed, cleaned, keeping the two leading slashes of a
// path spelled as a UNC one when unc says it is one.
func cleanUNC(p string, unc bool) string {
	unc = unc && uncSpelled(p)
	p = path.Clean(p)
	if unc {
		p = "/" + p
	}
	return p
}

// uncRoot reports whether sourcePath, the source root of files, is a UNC
// path (#1833 review). `\\srv\share` is one: only Windows spells a path so.
// `//srv/share`, as a Windows writer has recorded a UNC root since v0.45.0
// (#1047), is one only when a stored file of it is spelled as one too. A
// ghostship writer on POSIX recorded its root as configured before v0.52.0,
// so `//Volumes/data` too, which POSIX reads as /Volumes/data, and its
// scanner the files under it cleaned, as /Volumes/data/x.txt.
func uncRoot(sourcePath string, files []FileEntry) bool {
	if !uncSpelled(strings.ReplaceAll(sourcePath, `\`, "/")) {
		return false
	}
	if strings.HasPrefix(sourcePath, `\\`) {
		return true
	}
	for i := range files {
		if f := &files[i]; f.S3Key != "" && uncSpelled(strings.ReplaceAll(f.Path, `\`, "/")) {
			return true
		}
	}
	return false
}

// rootKey is sourcePath, a source root, in the clean slash form
// FilesOutsideRoot compares its files with, read as a UNC path when unc says
// it is one (uncRoot): one key for every spelling of a root.
func rootKey(sourcePath string, unc bool) string {
	return cleanUNC(slashed(windowsRoot(sourcePath), sourcePath), unc)
}

// windowsRoot reports whether a source root is a Windows one, whose `\` is a
// separator on any OS: an absolute Windows path (windowsSourcePath), a
// drive-relative one ("C:foo"), or one judged so by windowsPath, as `.\data`
// or "data\" (#1785).
func windowsRoot(p string) bool {
	return windowsSourcePath(p) || hasDrive(p) || windowsPath(p)
}

// pathReading is how a reader reads the paths one version records: which
// are a Windows writer's, whose `\` is a separator on any OS (windowsFile).
// It is the one judgement the root rule (FilesOutsideRoot), restore's layout
// and --file matching, ListFiles and dvc export share (#1836): restore asked
// only whether the root was an absolute Windows path, so on POSIX it wrote a
// Windows writer's relative root's `data\sub\y.txt` as one flat name.
type pathReading struct {
	root string
	// windows is whether the version is a Windows writer's as a whole
	// (readingOf), for a root that says nothing of the writer's OS.
	windows bool
}

// readingOf is how the paths of a version whose source root is sourcePath,
// and which records files, are read.
//
// #1886 review round 2: a root of "." or none says nothing of the writer's
// OS. A v0.51.1 ghostship agent with a relative watch path records ".", and
// a POSIX writer's top-level name may hold a `\`, as `a\b.txt` beside
// sub/c.txt, so judged alone (windowsPath) that name read as a/b.txt. Under
// such a root the version is judged as a whole: a Windows writer's only when
// no path it records holds "/" and one holds `\`, as a Windows writer before
// v0.45.0 recorded "." with `sub\y.txt`. A named relative root, as "data" or
// `.\data`, holds every path under a directory, so a POSIX writer's paths
// under it hold "/", and each is judged alone.
func readingOf(sourcePath string, files []FileEntry) pathReading {
	r := pathReading{root: sourcePath}
	if sourcePath != "" && sourcePath != "." {
		return r
	}
	for i := range files {
		p := files[i].Path
		if strings.Contains(p, "/") {
			return pathReading{root: sourcePath}
		}
		if strings.Contains(p, `\`) {
			r.windows = true
		}
	}
	return r
}

// windowsFile reports whether entryPath, a path of the version, is a
// Windows writer's: its root is a Windows one (windowsRoot), or the path is
// spelled as only a Windows writer spells one (windowsPath), as under a
// Windows writer's relative root "data" (#1785). Under a root of "." or none
// the version as a whole says so (readingOf), and with none an absolute
// Windows path does too (windowsSourcePath).
func (r pathReading) windowsFile(entryPath string) bool {
	switch r.root {
	case "":
		return r.windows || windowsSourcePath(entryPath)
	case ".":
		return r.windows
	}
	return windowsRoot(r.root) || windowsPath(entryPath)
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
