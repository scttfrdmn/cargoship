package manifest

import (
	"path"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"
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
//
// #1826: such a path is under its root when it is but for the case of the
// root: NTFS and SMB compare names without case, and GetFullPathName keeps
// the case the user typed, so `c:\data\x` is under `C:\Data`. The names
// under the root aren't compared, and a POSIX writer's root keeps its case.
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
		if p := cleanSlash(w, f.Path); underRoot(r, p) || (w || unc) && underFoldedRoot(r, p) {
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
	// unc is whether the root is a UNC one (uncRoot), whose case, like a
	// Windows root's, names no other directory (#1826).
	unc bool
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
	r := pathReading{root: sourcePath, unc: uncRoot(sourcePath, files)}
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

// folds reports whether entryPath, a path of the version, is related to
// the root without the root's case (#1826): it is a Windows writer's
// (windowsFile), or the root is a UNC one.
func (r pathReading) folds(entryPath string) bool {
	return r.unc || r.windowsFile(entryPath)
}

// relative is entryPath, a path of the version, in slash form, relative to
// the version's root when it is under it and whole otherwise: where a
// restore of the version writes it (SelectiveExtractor.relativeEntryPath),
// and so where a prune places it (restoredAt). A Windows writer's `\` is a
// separator on any OS (windowsFile), and the root's case is folded when it
// has none (folds).
func (r pathReading) relative(entryPath string) string {
	win := r.windowsFile(entryPath)
	return relativeTo(slashed(win, r.root), slashed(win, entryPath), r.folds(entryPath))
}

// SourceRelative returns how each path of m relates to m's source root, as a
// restore of m places it (pathReading.relative): the path relative to the
// root, in slash form, and whether it is under the root. A path that isn't
// under it comes back whole, in slash form. With no root recorded, none is.
//
// #1943: the sync delta (ComputeDelta), upload --incremental's index
// (pipeline.NewIncrementalScanner) and sync's split of a dataset by its root
// related each path as RelativeToSource does, which can't tell a UNC root in
// slash form, `//srv/share`, as a Windows writer has recorded one since
// v0.45.0, from a POSIX root, so it kept the root's case. A file the older
// version stored under `//srv/share` was new to a scan of `//SRV/share`, and
// uploaded again.
func SourceRelative(m *Manifest) func(entryPath string) (rel string, under bool) {
	rd := readingOf(m.SourcePath, m.Files)
	return func(entryPath string) (string, bool) {
		rel := rd.relative(entryPath)
		return rel, rel != slashed(rd.windowsFile(entryPath), entryPath)
	}
}

// PlacedFiles indexes m's entries by where a restore of m places them
// (SourceRelative), for a reader that matches a scan of the source against
// them: upload --incremental's index (pipeline.NewIncrementalScanner), and
// the sync delta (ComputeDelta). Of two entries of one path from one
// version, as a split file's parts, the last is kept, as before.
//
// #1943 review round 2: of two other entries at one place, the last won too.
// A version that holds both spellings of a UNC root in slash form, as a
// v0.51.1 dataset prune compacts a chain of //SRV/share on //srv/share, holds
// x.txt under each, and files are sorted by path, so its //srv/share/x.txt
// won over a newer version's //SRV/share/x.txt, and a source holding the
// newer x.txt was uploaded again on every run. A newer version of
// //srv/share merges over its //SRV/share/x.txt, which is a spelling of its
// root, but not over its //srv/share/x.txt, which is another of that
// version's entries, so the merged view holds that path twice, from two
// versions. The one that places first wins (placedFirst).
//
// #1982: but of two entries of one version under two spellings of its root
// that aren't known to hold the same bytes (sameBytes), neither is the file
// at the place. Nothing the version records orders them, and the one under
// the root as recorded can be the older copy, so a source that held it was
// unchanged, while MergeChain keeps both and a restore refuses. The place
// is left out, so a scan of the source finds the file new and stores it
// again, and the version that does decides the place.
func PlacedFiles(m *Manifest) map[string]FileEntry {
	index, _ := PlacedFilesAndCopies(m)
	return index
}

// PlacedFilesAndCopies is PlacedFiles, with the places it leaves out: those
// where one version holds two copies of a file, under two spellings of its
// root, that nothing orders (#1982). Both copies stand there, so a reader
// that finds no regular file at such a place, as `upload --incremental` at a
// link, says so (NotRegularPath.Unordered), as a sync does (#1972).
func PlacedFilesAndCopies(m *Manifest) (index map[string]FileEntry, copies map[string]bool) {
	index, _ = placeFiles(m)
	for rel, e := range index {
		if e.unordered {
			if copies == nil {
				copies = make(map[string]bool)
			}
			copies[rel] = true
			delete(index, rel)
		}
	}
	return index, copies
}

// placeFiles is PlacedFiles, with the paths of the entries another entry
// placed at the same place won over (shadowed): another spelling of the file
// the place holds. Each is returned once, in the order it lost, and a path
// that one of the entries kept has, as an older version's copy of a newer
// one's path, isn't one, since the place still holds a file there. #1982:
// a place of two copies that nothing orders keeps the entry that places
// first, marked unordered and unstored (no S3Key), as an entry a failed run
// recorded is (#902), so the sync delta stores the file again, and a
// deletion records each spelling.
func placeFiles(m *Manifest) (index map[string]FileEntry, shadowed []string) {
	place := SourceRelative(m)
	index = make(map[string]FileEntry, len(m.Files))
	var lost []string
	var unordered map[string]bool // #1982: places of two copies of one version
	for _, f := range m.Files {
		rel, _ := place(f.Path)
		cur, taken := index[rel]
		if taken && cur.chainDepth == f.chainDepth && slashed(true, cur.Path) != slashed(true, f.Path) && !sameBytes(cur, f) {
			if unordered == nil {
				unordered = make(map[string]bool)
			}
			unordered[rel] = true
		}
		switch {
		case !taken || cur.Path == f.Path && cur.chainDepth == f.chainDepth:
			index[rel] = f
		case placedFirst(m, f, cur):
			index[rel] = f
			lost = append(lost, cur.Path)
		default:
			lost = append(lost, f.Path)
		}
	}
	for rel := range unordered {
		e := index[rel]
		e.S3Key, e.unordered = "", true
		index[rel] = e
	}
	seen := make(map[string]bool, len(index)+len(lost))
	for _, f := range index {
		seen[f.Path] = true
	}
	for _, p := range lost {
		if !seen[p] {
			seen[p] = true
			shadowed = append(shadowed, p)
		}
	}
	return index, shadowed
}

// placedFirst reports whether f, an entry of m, places before cur, an entry
// of m at the same place that isn't of f's path from f's version: it is the
// newer version's (the lower chainDepth, as a restore lets the newer of two
// names win), or, of one version's, it is under m's root as m spells it and
// cur isn't.
func placedFirst(m *Manifest, f, cur FileEntry) bool {
	if f.chainDepth != cur.chainDepth {
		return f.chainDepth < cur.chainDepth
	}
	spelled := func(e FileEntry) bool { return RelativeToSource(m.SourcePath, e.Path) != e.Path }
	return spelled(f) && !spelled(cur)
}

// windowsVersion reports whether m is a Windows writer's version, whose
// root's case names no other directory (#1826): its root is a Windows one
// (windowsRoot) or a UNC one (uncRoot), or a stored path of it is a Windows
// writer's (pathReading.windowsFile).
func windowsVersion(m *Manifest) bool {
	if windowsRoot(m.SourcePath) || uncRoot(m.SourcePath, m.Files) {
		return true
	}
	rd := readingOf(m.SourcePath, m.Files)
	for i := range m.Files {
		if f := &m.Files[i]; f.S3Key != "" && rd.windowsFile(f.Path) {
			return true
		}
	}
	return false
}

// windowsRootOf reports whether m's root is a Windows writer's, whose case
// names no other directory (#1826): windowsVersion, judged by the root and
// the stored paths under it. #2828: a merged view under --allow-mixed-roots,
// as a prune compacts it and a fleet writer's cache saves it, holds its
// versions' entries outside its own root, and one of a Windows writer's,
// C:\Data\a, made the view's Linux root /data a Windows one
// (windowsVersion), and so /Data, the same but for case, one root with it
// (chainRootsOf): the merge over the view keyed /data/x as /Data/x, a newer
// version's, and dropped it, and a prune named no drop. A root of "." or
// none is judged by the whole version, as readingOf judges it.
func windowsRootOf(m *Manifest) bool {
	if windowsRoot(m.SourcePath) || uncRoot(m.SourcePath, m.Files) {
		return true
	}
	rd := readingOf(m.SourcePath, m.Files)
	whole := m.SourcePath == "" || m.SourcePath == "."
	root := cleanSlash(true, m.SourcePath)
	for i := range m.Files {
		f := &m.Files[i]
		if f.S3Key == "" || !rd.windowsFile(f.Path) {
			continue
		}
		if p := cleanSlash(true, f.Path); whole || underRoot(root, p) || underFoldedRoot(root, p) {
			return true
		}
	}
	return false
}

// rootOf is a version's source root as the root rule compares it.
type rootOf struct {
	ok  bool   // the version records a root
	key string // rootKey
	// win is whether the root is a Windows writer's (windowsRootOf), so
	// that a root the same but for case is the same root (#1826).
	win bool
}

// same reports whether r and o are one root: their keys are equal, or equal
// but for case (sameButCase) when either is a Windows writer's. A macOS or
// Linux root is compared with its case, even on a case-insensitive volume
// such as macOS's default, so spell it as the version records it.
func (r rootOf) same(o rootOf) bool {
	return r.key == o.key || (r.win || o.win) && sameButCase(r.key, o.key)
}

// sameButCase reports whether a and b are one name but for case: rune by
// rune, each pair of one UTF-8 width and equal under strings.EqualFold.
// EqualFold folds more than NTFS does: the Kelvin sign (U+212A) folds to k,
// and ſ (U+017F) to s, but NTFS's upcase table keeps each pair apart, and
// the root rule (underFoldedRoot) compares a root's bytes, so such roots
// counted as one for an upload and as two for a restore (#1826 review round
// 2). One byte length isn't enough (round 3): `C:\Ks\s` and `C:\kſ\ſ` are
// nine bytes each. Pairs of one width line the two names up byte for byte,
// so MergeChain can respell a root in place (mergeKeys).
func sameButCase(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	for a != "" {
		_, n := utf8.DecodeRuneInString(a)
		if _, m := utf8.DecodeRuneInString(b); m != n || !strings.EqualFold(a[:n], b[:n]) {
			return false
		}
		a, b = a[n:], b[n:]
	}
	return true
}

// chainRootsOf returns the root of each version of chain, as MixedSourceRoots
// and MergeChain compare them. A version's files say whether its root is a
// UNC one (uncRoot) and a Windows writer's (windowsRootOf), and they say it
// of each version whose root is spelled the same but for case, so that one
// that records no file, as a deletion-only version, agrees.
func chainRootsOf(chain []*Manifest) []rootOf {
	var unc, win []string // distinct keys
	for _, m := range chain {
		if m == nil || m.SourcePath == "" {
			continue
		}
		if k := rootKey(m.SourcePath, true); uncRoot(m.SourcePath, m.Files) && !slices.Contains(unc, k) {
			unc = append(unc, k)
		}
	}
	fold := func(keys []string, k string) bool {
		return slices.ContainsFunc(keys, func(o string) bool { return sameButCase(o, k) })
	}
	roots := make([]rootOf, len(chain))
	for i, m := range chain {
		if m == nil || m.SourcePath == "" {
			continue
		}
		u := fold(unc, rootKey(m.SourcePath, true))
		roots[i] = rootOf{ok: true, key: rootKey(m.SourcePath, u), win: u || windowsRootOf(m)}
		if roots[i].win && !slices.Contains(win, roots[i].key) {
			win = append(win, roots[i].key)
		}
	}
	for i := range roots {
		if roots[i].ok && !roots[i].win {
			roots[i].win = fold(win, roots[i].key)
		}
	}
	return roots
}

// underFoldedRoot is underRoot with root's case folded (sameButCase),
// as a Windows volume compares names (#1826): root and p are in cleanSlash
// form, and only the part of p that is root is compared without case. A
// root of "." or "/" has no case to fold.
func underFoldedRoot(root, p string) bool {
	if root == "." || root == "/" {
		return false
	}
	n := len(root)
	return len(p) >= n && sameButCase(p[:n], root) && (len(p) == n || p[n] == '/')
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
