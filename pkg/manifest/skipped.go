package manifest

import (
	"fmt"
	"io/fs"
	"path/filepath"
	"strings"
)

// MaxNamedSkipped caps how many skipped entries a scan names one by one; past it,
// a scan only counts them (#1010, #1239).
const MaxNamedSkipped = 20

// SkippedEntry is a source entry a scan left out because it isn't a regular file.
type SkippedEntry struct {
	// Path is the entry's absolute path.
	Path string
	// Type is the entry's type bits: fs.ModeSymlink, fs.ModeNamedPipe and so on.
	Type fs.FileMode
	// Target is where the entry points, for a source root that is a symbolic
	// link and was skipped all the same (#1359). Empty for any other entry.
	Target string
}

// Reason describes why the entry was skipped, for a warning.
func (e SkippedEntry) Reason() string {
	if e.Type&fs.ModeSymlink != 0 && e.Target != "" {
		return fmt.Sprintf("symbolic link to %s (not followed)", e.Target)
	}
	if e.Type&fs.ModeSymlink != 0 {
		return "symbolic link (not followed)"
	}
	return fmt.Sprintf("not a regular file (%s)", e.Type)
}

// LocalTree is what a delta scan found under a source root.
type LocalTree struct {
	// Files are the regular files, which are all an upload can store.
	Files []FileInfo
	// Skipped names the first MaxNamedSkipped entries the scan left out.
	Skipped []SkippedEntry
	// Symlinks counts the symbolic links the scan skipped. They are never
	// followed (#1239).
	Symlinks int64
	// NonRegular counts the FIFOs, sockets and device nodes the scan skipped
	// (#693).
	NonRegular int64
	// SkippedPaths holds the type bits of every entry under the root the
	// scan skipped, past the MaxNamedSkipped that Skipped names, by its path
	// relative to the root in slash form (#1864). Pass it to ComputeDelta as
	// SyncOptions.SkippedPaths, so a file the previous version records at or
	// under a path that is now a link or a special file isn't taken for a
	// deleted one. Abs gives an entry's absolute path.
	SkippedPaths map[string]fs.FileMode
	// RestoreTemps holds the absolute path of every regular file the scan
	// left out for its name, that of a temporary file a stopped restore or
	// download left (IsRestoreTempName, #2660), in the order it found them.
	// A caller names each (RestoreTempNote). With delete tracking, a file of
	// that name a version before v0.55.0 stored is recorded deleted, as a
	// file an exclude pattern now matches is.
	RestoreTemps []string
	// Root is the absolute source root the scan walked.
	Root string

	// rootTarget is where the source root points when it is a symbolic link
	// the scan skipped (#1359).
	rootTarget string
}

// Abs returns the absolute path of rel, a path under the scanned root in
// slash form, as a SkippedPaths key or a NotRegularPath's At is.
func (t *LocalTree) Abs(rel string) string {
	return filepath.Join(t.Root, filepath.FromSlash(rel))
}

// skip records an entry the scan left out.
func (t *LocalTree) skip(path string, mode fs.FileMode) {
	if mode&fs.ModeSymlink != 0 {
		t.Symlinks++
	} else {
		t.NonRegular++
	}
	if len(t.Skipped) < MaxNamedSkipped {
		t.Skipped = append(t.Skipped, SkippedEntry{Path: path, Type: mode.Type()})
	}
}

// skipUnder records an entry under the root the scan left out, at path, and
// at rel, its path relative to the root.
func (t *LocalTree) skipUnder(path, rel string, mode fs.FileMode) {
	t.skip(path, mode)
	if t.SkippedPaths == nil {
		t.SkippedPaths = make(map[string]fs.FileMode)
	}
	t.SkippedPaths[deltaKey(rel)] = mode.Type()
}

// NotRegularPath is a path the scan now finds as a symbolic link, a FIFO, a
// socket or a device node (a Windows junction is fs.ModeIrregular) where the
// previous version records a file, or under which it records files, as at a
// directory that is now a link (#1864). Nothing at or under the path is
// stored, since an upload stores regular files only and never follows a
// link, so a version records nothing there, and the previous version's
// copies stand, as `upload --incremental` keeps them (#1818). None of them is
// recorded deleted, with delete tracking or without.
type NotRegularPath struct {
	// At is the path relative to the source root, in slash form: the entry
	// the scan skipped. LocalTree.Abs gives its absolute path.
	At string
	// Type is the entry's type bits.
	Type fs.FileMode
	// Dir is true when the previous version's files are under At, which was
	// a directory, rather than at it.
	Dir bool
	// Files counts the previous version's files at or under At.
	Files int
	// Unstored counts those of them the previous version never stored a copy
	// of (#902), which no copy of stands.
	Unstored int
	// Unordered counts those of them the previous version stores two copies
	// of, under two spellings of its root, with nothing that records which is
	// newer (#1982 review round 2). Both copies stand.
	Unordered int
}

// Note is the line a run prints about p, found at path. It is the one line
// for such a path: sync's and ghostship run's (#1864), and `upload
// --incremental`'s, whose pipeline.NotRegularEntry.Note returns it for a
// tracked entry (#1818).
func (p NotRegularPath) Note(path string) string {
	kind := "a symbolic link"
	if p.Type&fs.ModeSymlink == 0 {
		kind = fmt.Sprintf("not a regular file (%s)", p.Type)
	}
	stored := p.Files - p.Unstored
	var what string
	switch {
	case !p.Dir && p.Unordered > 0:
		what = "not stored; the previous version's two copies of it, under two spellings of its root, stand, " +
			"and nothing records which is newer"
	case !p.Dir && stored > 0:
		what = "not stored; the previous version's copy stands"
	case !p.Dir:
		what = "not stored, and the previous version never stored a copy of it either"
	case stored == p.Files && p.Files == 1:
		what = "nothing under it is stored; the previous version's copy of the file under it stands"
	case stored == p.Files:
		what = fmt.Sprintf("nothing under it is stored; the previous version's copies of the %d files under it stand", p.Files)
	case stored == 0 && p.Files == 1:
		what = "nothing under it is stored, and the previous version never stored a copy of the file under it either"
	case stored == 0:
		what = fmt.Sprintf("nothing under it is stored, and the previous version never stored a copy of the %d files "+
			"under it either", p.Files)
	default:
		what = fmt.Sprintf("nothing under it is stored; the previous version's copies of %d of the %d files under it "+
			"stand, and it never stored a copy of the rest", stored, p.Files)
	}
	return fmt.Sprintf("⚠️  %q is now %s: %s\n", path, kind, what)
}

// NothingToUpload returns a *NothingToUploadError when the scan found entries
// but no regular file, and nil otherwise. An empty tree is not an error.
func (t *LocalTree) NothingToUpload(root string) error {
	temps := int64(len(t.RestoreTemps)) // #2660 review: they are skipped entries too
	if len(t.Files) > 0 || t.Symlinks+t.NonRegular+temps == 0 {
		return nil
	}
	return &NothingToUploadError{Root: root, Symlinks: t.Symlinks, NonRegular: t.NonRegular, RestoreTemps: temps,
		RootTarget: t.rootTarget}
}

// skipRoot records a source root that is a symbolic link to target, which the
// scan doesn't follow (#1336, #1359).
func (t *LocalTree) skipRoot(path string, mode fs.FileMode, target string) {
	t.skip(path, mode)
	t.rootTarget = target
	if n := len(t.Skipped); n > 0 && t.Skipped[n-1].Path == path {
		t.Skipped[n-1].Target = target
	}
}

// NothingToUploadError reports a source that holds entries but no regular file
// (#1239): only symbolic links, which are not followed, or FIFOs, sockets and
// device nodes, which can't be archived. Uploading it wrote a manifest with no
// files and reported success. #2660 review: or the temporary files of a
// stopped restore, which aren't backed up (IsRestoreTempName).
type NothingToUploadError struct {
	Root       string
	Symlinks   int64
	NonRegular int64
	// RestoreTemps counts the regular files left out for their names, those
	// of a stopped restore's temporary files (#2660).
	RestoreTemps int64
	// RootTarget is where Root points when Root itself is a symbolic link the
	// scan didn't follow (#1359). upload and sync resolve such a root before
	// they scan; a caller that doesn't gets this.
	RootTarget string
}

func (e *NothingToUploadError) Error() string {
	if e.RootTarget != "" {
		return fmt.Sprintf("nothing to upload: 1 symbolic link skipped: the source path %s is a symbolic link to %s, "+
			"which is not followed here; pass %s itself", e.Root, e.RootTarget, e.RootTarget)
	}
	var skipped []string
	if e.Symlinks > 0 {
		skipped = append(skipped, countNoun(e.Symlinks, "symbolic link", "symbolic links"))
	}
	if e.NonRegular > 0 {
		skipped = append(skipped, countNoun(e.NonRegular,
			"non-regular file (FIFO, socket or device)", "non-regular files (FIFOs, sockets or devices)"))
	}
	const links = "CargoShip stores regular files only and does not follow symbolic links: point it at the directory " +
		"that holds the files themselves"
	if e.RestoreTemps == 0 {
		return fmt.Sprintf("nothing to upload: %s skipped, and %s holds no regular files. %s",
			strings.Join(skipped, " and "), e.Root, links)
	}
	// #2660 review: a restore's temporary file is a regular file, so the
	// source holds nothing else, not "no regular files".
	skipped = append(skipped, countNoun(e.RestoreTemps, "temporary file of a stopped restore or download",
		"temporary files of a stopped restore or download"))
	// #3019: and each form of a probe's name (#2888), which it named none of.
	why := fmt.Sprintf("A file named as a restore's temporary file (%s<%d hex digits>.tmp, #2660) or one of its probes "+
		"(%s<%d hex digits>.tmp, %s<%d hex digits>%s or %s<%d hex digits>%s, #2888) isn't backed up: delete them once "+
		"no restore or download into the directory is running, or rename one that is yours to back it up",
		restoreTempPrefix, restoreTempHexDigits, shortNameProbePrefix, restoreTempHexDigits,
		caseProbePrefix, probeHexDigits, caseProbeSuffix, normProbePrefix, probeHexDigits, normProbeNFC)
	if e.Symlinks+e.NonRegular > 0 {
		why = links + ". " + why
	}
	return fmt.Sprintf("nothing to upload: %s skipped, and %s holds nothing else. %s", strings.Join(skipped, " and "),
		e.Root, why)
}

func countNoun(n int64, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	return fmt.Sprintf("%d %s", n, many)
}
