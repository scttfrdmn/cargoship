package manifest

import (
	"fmt"
	"io/fs"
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
	// SkippedPaths holds every entry under the root the scan skipped, past
	// the MaxNamedSkipped that Skipped names, by its path relative to the
	// root in slash form (#1864). Pass it to ComputeDelta as
	// SyncOptions.SkippedPaths, so a file the previous version records that
	// is now a link or a special file isn't taken for a deleted one.
	SkippedPaths map[string]SkippedEntry

	// rootTarget is where the source root points when it is a symbolic link
	// the scan skipped (#1359).
	rootTarget string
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

// skipUnder records an entry under the root the scan left out, at rel, its
// path relative to the root.
func (t *LocalTree) skipUnder(path, rel string, mode fs.FileMode) {
	t.skip(path, mode)
	if t.SkippedPaths == nil {
		t.SkippedPaths = make(map[string]SkippedEntry)
	}
	t.SkippedPaths[deltaKey(rel)] = SkippedEntry{Path: path, Type: mode.Type()}
}

// NotRegularFile is a file the previous version records at a path the scan
// now finds as a symbolic link, a FIFO, a socket or a device node (#1864).
// It isn't stored, since an upload stores regular files only and never
// follows a link, so a version records nothing at the path, and the
// previous version's copy stands, as `upload --incremental` keeps it
// (#1818). It isn't recorded deleted, with delete tracking or without.
type NotRegularFile struct {
	// SkippedEntry is what the scan found at the path: its Path, the
	// absolute path the walk found, and its Type.
	SkippedEntry
	// Previous is the previous version's file at the path, whose copy
	// stands.
	Previous FileEntry
}

// Note is the line a run prints about f. It is the one line for such a
// path: sync's (#1864), and `upload --incremental`'s, whose
// pipeline.NotRegularEntry.Note returns it for a tracked entry (#1818).
func (f NotRegularFile) Note() string {
	kind := "a symbolic link"
	if f.Type&fs.ModeSymlink == 0 {
		kind = fmt.Sprintf("not a regular file (%s)", f.Type)
	}
	return fmt.Sprintf("⚠️  %q is now %s: not stored; the previous version's copy stands\n", f.Path, kind)
}

// NothingToUpload returns a *NothingToUploadError when the scan found entries
// but no regular file, and nil otherwise. An empty tree is not an error.
func (t *LocalTree) NothingToUpload(root string) error {
	if len(t.Files) > 0 || t.Symlinks+t.NonRegular == 0 {
		return nil
	}
	return &NothingToUploadError{Root: root, Symlinks: t.Symlinks, NonRegular: t.NonRegular, RootTarget: t.rootTarget}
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
// files and reported success.
type NothingToUploadError struct {
	Root       string
	Symlinks   int64
	NonRegular int64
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
	return fmt.Sprintf("nothing to upload: %s skipped, and %s holds no regular files. CargoShip stores "+
		"regular files only and does not follow symbolic links: point it at the directory that holds "+
		"the files themselves", strings.Join(skipped, " and "), e.Root)
}

func countNoun(n int64, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	return fmt.Sprintf("%d %s", n, many)
}
