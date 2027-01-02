package cmd

import (
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/scttfrdmn/cargoship/pkg/fleet"
	"github.com/scttfrdmn/cargoship/pkg/launch"
)

// rootLinks pins each watch path that is a followed symbolic link to the
// directory it resolved to when the writer first backed it up (#1359): watch
// path -> directory. In pull mode it is kept in the writer's baseline
// (fleet.Baseline.RootLinks), so it survives restarts.
type rootLinks map[string]string

// rootLinkHints is what a refusal of a symlinked watch path tells the operator
// to do, which depends on how the agent was started. Each is a format with
// one %s, the directory the link points to now (optIn) or was pinned to
// (repin).
type rootLinkHints struct {
	optIn string
	repin string
}

var (
	// pullRootLinkHints: --config-url, where the signed config and the
	// baseline decide.
	pullRootLinkHints = rootLinkHints{
		optIn: "Set follow_root_symlink: true on this watch path in the signed config (it widens scope, so publish " +
			"that version with allow_scope_expansion: true), or watch %s itself",
		repin: "Point the link back at %s, or publish a config version with allow_scope_expansion: true, which lets " +
			"this writer pin the link afresh",
	}
	// fileRootLinkHints: --config, which has no baseline, so pins last only
	// as long as the process.
	fileRootLinkHints = rootLinkHints{
		optIn: "Set follow_root_symlink: true on this watch path in the config, or watch %s itself",
		repin: "Point the link back at %s, or restart the agent: with a config file (--config) it keeps its pins only " +
			"while it runs",
	}
	// argRootLinkHints: SOURCE_DIR S3_URL, which can't opt in.
	argRootLinkHints = rootLinkHints{
		optIn: "Pass %s itself, or run ghostship from a config whose watch path sets follow_root_symlink: true",
	}
)

// watchRoot returns the directory a ghostship cycle backs up for watch path
// path (#1359), and whether that directory is to be pinned now. pinned is the
// directory the path is already pinned to, "" for none.
//
// A path is followed through a symbolic link when the path itself is one, or
// when any directory above it is (#1417): /x/share/docs, where share is a
// link, reads wherever share points, exactly as a link at docs would. Each
// component of the absolute path is checked, so a link anywhere in it counts.
// On Windows a junction or a mount point is a link too (linkInPath, #2205).
//
//   - A path reached through no link is backed up as it is, unless it is
//     pinned: a followed link that became a directory is refused like a link
//     that moved. A path that can't be read is left to the scan, which names
//     it (#705).
//   - A path reached through a link is refused unless follow is set (the
//     config's follow_root_symlink), and the refusal names the link and the
//     directory the path resolves to.
//   - A followed path must resolve to a directory, and to its pinned one once
//     it has a pin. The first time, it is pinned. Only the path is followed:
//     the scan still skips each link inside the tree.
func watchRoot(path string, follow bool, pinned string, hints rootLinkHints) (dir string, pin bool, err error) {
	if _, lerr := os.Lstat(path); lerr != nil {
		return path, false, nil
	}
	found := firstLink(path, osLinks.lstat)
	link := found.path
	if link == "" {
		// #2731 review round 2: a followed link that became a directory
		// once a widening config dropped its pin is pinned to itself
		// (selfPin, adoptedConfig.dirPins), so a link made there later is a
		// move. #2740: as is a followed directory on its first cycle.
		// #2758 review: that pin is the path, made absolute, and is matched
		// as that first, unresolved: resolved, a directory that doesn't
		// resolve (some Windows shares and reparse points) matched no pin,
		// and was refused on every cycle, where v0.54.0 backed it up.
		if follow && pinned != "" && pinned != absPath(path) && pinned != resolvedPin(path) {
			return "", false, fmt.Errorf("watch path %s is no longer reached through a symbolic link, but this writer "+
				"pinned it to %s when it first backed it up (#1359), so it refuses to back it up. "+hints.repin,
				path, pinned, pinned)
		}
		return path, false, nil
	}
	// #1717 follow-up: EvalSymlinks of a relative path through a relative
	// link is relative, and a pin is kept in the baseline, so from another
	// working directory it named another directory. #1769 review: the path is
	// made absolute first, so a link in the working directory is resolved
	// too; made absolute after, through $PWD, the pin kept that link, and a
	// link repointed since matched it.
	// #2205: through a junction too, which EvalSymlinks doesn't follow.
	resolved, rerr := resolveRoot(path, osLinks)
	// what says how path reaches the directory it resolves to (to).
	what := func(to string) string {
		if link == path || link == absPath(path) {
			return "is " + linkKind(found.mode) + " to " + to
		}
		return fmt.Sprintf("resolves to %s through the %s %s", to, linkNoun(found.mode), link)
	}
	if !follow {
		to := resolved
		if rerr != nil {
			to = rootLinkTarget(path)
		}
		return "", false, fmt.Errorf("watch path %s %s, and ghostship follows a symlinked watch path "+
			"only when its config sets follow_root_symlink: true on it (#1359). "+hints.optIn, path, what(to), to)
	}
	if rerr != nil {
		return "", false, fmt.Errorf("watch path %s %s, which doesn't resolve to a directory: %w",
			path, what(rootLinkTarget(path)), rerr)
	}
	if st, serr := os.Stat(resolved); serr != nil || !st.IsDir() {
		return "", false, fmt.Errorf("watch path %s %s, which is not a directory", path, what(resolved))
	}
	switch {
	case pinned == "":
		return resolved, true, nil
	case pinned == resolved:
		return resolved, false, nil
	case !filepath.IsAbs(pinned) && resolvedPin(pinned) == resolved:
		// A relative pin saved before the #1717 follow-up, of the directory
		// it names from here: pinned again, absolute.
		return resolved, true, nil
	}
	return "", false, fmt.Errorf("watch path %s %s, but this writer pinned it to %s when it first "+
		"backed it up (#1359), so it refuses to back up %s. "+hints.repin, path, what(resolved), pinned, resolved, pinned)
}

// resolvedPin is the directory a relative pin names from here, through every
// link, the working directory's included, as watchRoot resolves a path; ""
// when it names none.
func resolvedPin(pinned string) string {
	dir, err := resolvePinned(pinned)
	if err != nil {
		return ""
	}
	return dir
}

// resolvePinned is resolveRoot through package os, what resolvedPin reads,
// but in a test, which makes it fail, as on a share that doesn't resolve
// (#2758 review).
var resolvePinned = func(path string) (string, error) { return resolveRoot(path, osLinks) }

// underWorkingDir is a relative path joined to the working directory, and an
// absolute one as it is. Unlike filepath.Abs it doesn't clean the path, so a
// ".." after a link is the parent of the link's target, as the OS reads it,
// rather than of the link.
func underWorkingDir(path string) string {
	if filepath.IsAbs(path) {
		return path
	}
	wd, err := os.Getwd()
	if err != nil {
		return path
	}
	if path != "" && os.IsPathSeparator(path[0]) {
		return filepath.VolumeName(wd) + path // a Windows path rooted on the working directory's drive
	}
	return wd + string(filepath.Separator) + path
}

// absPath is path made absolute, or path itself when it can't be.
func absPath(path string) string {
	if abs, err := filepath.Abs(path); err == nil {
		return abs
	}
	return path
}

// linkInPath returns the first component of path, made absolute, that is a
// link: path itself, or a directory above it (#1417). It returns "" when no
// component is one, or when one can't be read (the scan then names the path,
// #705). Each component is checked with Lstat, rather than comparing the path
// with filepath.EvalSymlinks', which on Windows also rewrites a short (8.3)
// name or a component's case without any link.
//
// #2205: a link is what dvc status takes for one (linkOnPath, #1829): a
// symbolic link, or on Windows a junction or a mount point, which Lstat gives
// ModeIrregular without ModeDir since Go 1.23. The OS follows either, and a
// junction needs no privilege to make (mklink /J), so with only ModeSymlink a
// junction above the watch path reopened #1417's escape. A volume mount point
// counts too: it has a junction's reparse tag, so Lstat can't tell the two
// apart, and a junction any user makes can name a volume as well. A OneDrive
// folder, ModeDir with ModeIrregular, is a directory, not a link.
//
// #1614: the components are taken as written, not cleaned as text first. The
// OS resolves a ".." after a link from the link's target, so /x/link/../secret
// cleaned to /x/secret, where no link was found, while the scan read
// wherever link/.. resolves. A ".." here comes before any link, so it is the
// parent the OS takes too.
func linkInPath(path string) string { return firstLink(path, os.Lstat).path }

// linkReader reads the links on a path: os.Lstat and os.Readlink, but in a
// test.
type linkReader struct {
	lstat    func(string) (fs.FileInfo, error)
	readlink func(string) (string, error)
}

// osLinks reads links with package os.
var osLinks = linkReader{lstat: os.Lstat, readlink: os.Readlink}

// maxRootLinks is how many links followLinks follows on one path before it
// gives up, as filepath.EvalSymlinks does.
const maxRootLinks = 255

// resolveRoot is the directory path resolves to, through every link on it,
// made absolute first (underWorkingDir): what watchRoot follows a watch path
// to, and pins. It is filepath.EvalSymlinks' result when no link is left in
// that. #2205: on Windows EvalSymlinks follows a symbolic link, but not a
// junction or a mount point, which Lstat gives ModeIrregular: it takes one in
// a parent for a file, and fails with "not a directory", and leaves one at
// the end of the path as it is, so the junction itself was the pin. Then
// each link is replaced by its target in turn (followLinks). A path neither
// resolves gives EvalSymlinks' error.
func resolveRoot(path string, links linkReader) (string, error) {
	p := underWorkingDir(path)
	resolved, err := filepath.EvalSymlinks(p)
	if err == nil && firstLink(resolved, links.lstat).path == "" {
		return resolved, nil
	}
	followed, ferr := followLinks(p, links)
	switch {
	case ferr == nil:
		return followed, nil
	case err != nil:
		return "", err
	}
	return "", ferr
}

// followLinks is p, an absolute path, with the first link on it (firstLink)
// replaced by its target, again until no link is left, and then given to
// filepath.EvalSymlinks, which cleans it and, on Windows, gives each name its
// case and the long form of a short (8.3) one, as for a path with no
// junction. A relative target is read from the link's directory, and one
// rooted on a drive (\data) from the link's drive.
func followLinks(p string, links linkReader) (string, error) {
	sep := string(filepath.Separator)
	for range maxRootLinks {
		l := firstLink(p, links.lstat)
		if l.path == "" {
			return filepath.EvalSymlinks(p)
		}
		target, err := links.readlink(l.path)
		if err != nil {
			return "", err
		}
		switch {
		case filepath.IsAbs(target):
		case filepath.VolumeName(target) == "" && target != "" && os.IsPathSeparator(target[0]):
			target = filepath.VolumeName(l.path) + target
		default:
			target = filepath.Dir(l.path) + sep + target
		}
		p = target
		if l.rest != "" {
			p += sep + l.rest
		}
	}
	return "", fmt.Errorf("more than %d links on the path", maxRootLinks)
}

// linkNoun is linkKind without its article: "symbolic link", or "junction,
// mount point or other reparse point".
func linkNoun(mode fs.FileMode) string { return strings.TrimPrefix(linkKind(mode), "a ") }

// rootLink is the first link on a path (firstLink): the component that is
// one, made absolute, its type bits, as lstat gives them, and what of the path
// follows it, as written. Its path is "" when there is none.
type rootLink struct {
	path string
	mode fs.FileMode
	rest string
}

// firstLink is linkInPath's walk, with each component read by lstat (os.Lstat
// but in a test), and what it found.
func firstLink(path string, lstat func(string) (fs.FileInfo, error)) rootLink {
	abs, err := absAsWritten(path)
	if err != nil {
		return rootLink{}
	}
	vol := filepath.VolumeName(abs)
	cur := vol + string(filepath.Separator)
	// #1614: a separator is a byte below utf8.RuneSelf. uint8(r) took the
	// low byte of any rune, so a component such as Яндекс (Я is U+042F) was
	// split at "/" and Lstat failed, which hid a link after it.
	isSep := func(r rune) bool { return r < utf8.RuneSelf && os.IsPathSeparator(byte(r)) }
	parts := strings.FieldsFunc(abs[len(vol):], isSep)
	for i, part := range parts {
		switch part {
		case ".":
			continue
		case "..":
			cur = filepath.Dir(cur)
			continue
		}
		cur = filepath.Join(cur, part)
		info, err := lstat(cur)
		if err != nil {
			return rootLink{}
		}
		if linkOnPath(info.Mode()) {
			return rootLink{path: cur, mode: info.Mode(), rest: strings.Join(parts[i+1:], string(filepath.Separator))}
		}
	}
	return rootLink{}
}

// cacheKeyPathAsWritten is the source path an agent before v0.52.0 keyed the
// manifest cache entry of watch path path by, given dir, the directory
// watchRoot gives for it now (#1939). It was the directory watchRoot gave
// then: path as written, or for a link it followed, what EvalSymlinks gives
// for path, which is relative for a relative path through relative links.
// dir when that can't be read. #3170: an entry under it is refused, not
// moved (refusedCacheRecords).
func cacheKeyPathAsWritten(path, dir string) string {
	if dir == path {
		return dir
	}
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		return resolved
	}
	return dir
}

// otherCacheKey is asWritten, the key path an agent before v0.52.0 kept the
// watch path's manifest cache entry under (cacheKeyPathAsWritten), when it
// isn't dir, the absolute path the cycle backs up; "" when it is.
func otherCacheKey(asWritten, dir string) string {
	if asWritten == dir {
		return ""
	}
	return asWritten
}

// absWatchDir is dir, the directory watchRoot gave for a watch path, made
// absolute, as a ghostship cycle backs it up (#1642 item 3): cleaned only
// when it can be read, since cleaning a ".." after a link could name a
// directory that exists (#1614); as written, joined to the working
// directory, otherwise. dir when it can't be made absolute.
func absWatchDir(dir string) string {
	if filepath.IsAbs(dir) {
		return dir
	}
	abs, err := absAsWritten(dir)
	if _, lErr := os.Lstat(dir); lErr == nil {
		abs, err = filepath.Abs(dir)
	}
	if err != nil {
		return dir
	}
	return abs
}

// absAsWritten makes path absolute without cleaning it, which would take a
// ".." after a link as text (#1614). A relative path is joined to the working
// directory. On Windows a path can also be relative to a drive: \data is on
// the working directory's drive, and C:data is in drive C's current
// directory. Joining either to the working directory as text named another
// directory.
func absAsWritten(path string) (string, error) {
	if filepath.IsAbs(path) {
		return path, nil
	}
	vol := filepath.VolumeName(path)
	rest := path[len(vol):]
	if vol == "" && rest != "" && os.IsPathSeparator(rest[0]) { // \data
		wd, err := os.Getwd()
		if err != nil {
			return "", err
		}
		return filepath.VolumeName(wd) + rest, nil
	}
	base, err := filepath.Abs(vol + ".") // the working directory, or for C:data drive C's
	if err != nil {
		return "", err
	}
	return base + string(filepath.Separator) + rest, nil
}

// rootLinkTarget is where the symbolic link path points, made absolute
// against the link's directory, for a link that doesn't resolve.
func rootLinkTarget(path string) string {
	t, err := os.Readlink(path)
	if err != nil {
		return path
	}
	if !filepath.IsAbs(t) {
		t = filepath.Join(filepath.Dir(path), t)
	}
	return t
}

// carryRootLinks returns the pins a writer keeps when it adopts next in place
// of the config whose pins are prev (#1359): those of next's watch paths that
// still follow a link. changed reports whether next is another config than
// prev's, not the same bytes again. A changed config that sets
// allow_scope_expansion keeps none, so the writer pins each link afresh: that
// is how an operator lets a writer follow a link that moved.
//
// #2712: repin is the directories of the pins such a config dropped, by
// watch path, which the next cycle that backs the path up compares with the
// directory it backs up (takeRepin): a link repointed on the box was adopted
// at the next widening config, logged as a first pin. prevRepin is the ones
// prev's config kept, which carry over until a cycle resolves them, for
// next's watch paths that still follow a link.
func carryRootLinks(prev, prevRepin rootLinks, changed bool, next *launch.GhostShipConfig) (pins, repin rootLinks) {
	pins, repin = rootLinks{}, rootLinks{}
	drop := changed && next.AllowScopeExpansion
	for _, wp := range next.WatchPaths {
		if !wp.FollowRootSymlink {
			continue
		}
		dir, pinned := prev[wp.Path]
		switch {
		case pinned && !drop:
			pins[wp.Path] = dir
		case pinned:
			repin[wp.Path] = dir
		default:
			if from, ok := prevRepin[wp.Path]; ok {
				repin[wp.Path] = from
			}
		}
	}
	return pins, repin
}

// carryPins is carryRootLinks of a config's pins of links and of the
// directories pinned to themselves (#2731 review round 3), kept apart, with
// prevRepin the dropped pins of both: a config that drops them keeps each
// directory's too until a cycle compares it.
func carryPins(links, dirs, prevRepin rootLinks, changed bool, next *launch.GhostShipConfig) (nextLinks, nextDirs, repin rootLinks) {
	nextLinks, repin = carryRootLinks(links, prevRepin, changed, next)
	nextDirs, dropped := carryRootLinks(dirs, nil, changed, next)
	maps.Copy(repin, dropped)
	return nextLinks, nextDirs, repin
}

// carryRepins returns the moves of followed links (#2712) a writer keeps
// reporting when it adopts next in place of the config whose moves are prev:
// those of next's followed watch paths when next is the same config again,
// as on a restart, and none when changed reports another one. A later config
// version acknowledges them: the operator who publishes one has had every
// heartbeat since the move to see it in. A move found under that version
// (takeRepin) is reported until the one after it.
func carryRepins(prev map[string]fleet.Repin, changed bool, next *launch.GhostShipConfig) map[string]fleet.Repin {
	if changed || len(prev) == 0 {
		return nil
	}
	repins := map[string]fleet.Repin{}
	for _, wp := range next.WatchPaths {
		if r, ok := prev[wp.Path]; ok && wp.FollowRootSymlink {
			repins[wp.Path] = r
		}
	}
	return repins
}

// sameRepin reports whether a and b record one move.
func sameRepin(a, b fleet.Repin) bool {
	return a.From == b.From && a.To == b.To && a.NotALink == b.NotALink && a.At.Equal(b.At)
}

// takeRepin resolves the pin a widening config dropped of watch path src
// (#2712), if a has one, once a cycle backs src up as dir: the directory it
// pins the path to, or, when notALink, src itself, a directory, no longer a
// link, as it resolves. from is that pin's directory, ok whether there was
// one, and moved whether dir is another directory (pinMoved). A move is
// recorded in a.repins at now, which every heartbeat then reports until the
// writer adopts a later config version (carryRepins). undo puts a's records
// back as they were, for a cycle that can't save them. A nil a, a writer
// that runs a local config, has none.
func (a *adoptedConfig) takeRepin(src, dir string, notALink bool, now time.Time) (from string, moved, ok bool, undo func()) {
	if a == nil {
		return "", false, false, func() {}
	}
	if from, ok = a.repinFrom[src]; !ok {
		return "", false, false, func() {}
	}
	prev, had := a.repins[src]
	delete(a.repinFrom, src)
	moved = pinMoved(from, dir)
	if moved {
		if a.repins == nil {
			a.repins = map[string]fleet.Repin{}
		}
		a.repins[src] = fleet.Repin{From: from, To: dir, NotALink: notALink, At: now.UTC().Round(0)}
	}
	return from, moved, true, func() {
		a.repinFrom[src] = from
		switch {
		case had:
			a.repins[src] = prev
		case moved:
			delete(a.repins, src)
		}
	}
}

// pinMoved reports whether dir, the directory a cycle backs a watch path up
// as, is another than from, the directory a dropped pin named (#2712). A
// relative pin, saved before the #1717 follow-up, names the directory it
// resolves to from here (resolvedPin), as watchRoot reads it (#2731 review
// round 2): compared as written, it named another directory than the same
// one pinned again absolute.
func pinMoved(from, dir string) bool {
	return from != dir && (filepath.IsAbs(from) || resolvedPin(from) != dir)
}

// repinOf is the move of watch path src that a's heartbeats report (#2712),
// or nil.
func (a *adoptedConfig) repinOf(src string) *fleet.Repin {
	if a == nil {
		return nil
	}
	r, ok := a.repins[src]
	if !ok {
		return nil
	}
	return &r
}

// selfPinning is nil but in a test, which sets it to run between the check
// that a followed watch path is a directory itself and its pin to itself
// (#2758 review): where it swaps a link in.
var selfPinning func(path string)

// selfPin is the pin of a followed watch path that watchRoot found reached
// through no link, to itself (#2731, #2740): the path, made absolute, or ""
// when it isn't a directory, left to the scan, which names it (#705).
//
// #2758 review: it isn't resolved again. Resolved, a link swapped in since
// watchRoot's check, to /etc say, was followed, and its target pinned, so the
// next cycle backed /etc up as the pinned directory, with no
// allow_scope_expansion and no warning. A path with no link on it is the
// directory itself, so pinned as it is, a link swapped in since is a move on
// the next cycle. It is read with Lstat, which follows no link at its end, so
// a link there now is refused, not pinned. Round 2, finding 2: only a link.
// A file, a FIFO or a socket isn't pinned, and is left to the scan, as
// before: refused here, it was refused on every cycle, as "not a directory
// now", which it never was.
func selfPin(path string) (string, error) {
	st, err := os.Lstat(path)
	switch {
	case err != nil:
		return "", nil
	case linkOnPath(st.Mode()):
		return "", fmt.Errorf("watch path %s, which follow_root_symlink is set on, is %s now, where this cycle found "+
			"no link on its path a moment before, so the cycle doesn't pin it or back it up (#1359, #2758): the next "+
			"cycle checks the path again", path, linkKind(st.Mode()))
	case !st.IsDir():
		return "", nil
	}
	if selfPinning != nil {
		selfPinning(path)
	}
	return absPath(path), nil
}
