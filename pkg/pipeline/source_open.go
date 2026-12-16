package pipeline

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/scttfrdmn/cargoship/internal/sourcefs"
	"github.com/scttfrdmn/cargoship/pkg/chunking"
)

// sourceIDKey is the chunking.File metadata key under which the scan records
// the identity of the file it found (#1711 review), for the open to compare.
const sourceIDKey = "source_id"

// scannedID is the identity the scan recorded for file, "" if none.
func scannedID(file chunking.File) string { return file.Metadata[sourceIDKey] }

// openContainedSourceFile opens fullPath for reading below sourceDir, following
// no symlink below it, closing the source-side TOCTOU/symlink-substitution hole
// (CSH-SEC-001, CWE-367 / CWE-59): the scanner validates a path at walk time, but
// consumers reopen it later, so a path swapped to a symlink in between would
// otherwise be followed and its target streamed to S3. A symlink anywhere on the
// path below the root is refused (#1711: a directory, not only the leaf), so the
// read is confined to what the scan found — not an SSH key or /etc material
// outside the tree, nor an excluded file inside it — enforcing the scanner's
// FollowSymlinks==false policy at *use* time rather than only at check time. The
// opened object must be a regular file.
//
// The root is opened afresh per call: the extra dir open is negligible against the
// per-file S3 PUT and avoids any shared-root lifecycle. When sourceDir is empty
// (not a normal upload path) the file's own directory is the root, so only the
// file itself is opened without following a link. Callers must Close the
// returned file.
//
// #1711 review: a rename isn't a link, so a file, or a directory on its path,
// renamed over the one the scan found was opened. scanned is the identity the
// scan recorded for the file (scanTrail.identity: device, inode number and
// birth time, or volume and file ID on Windows), and a file opened that has
// another is refused. "" skips the check, for a read of a file no scan found
// (the shard estimate's samples); the scan records an identity for every file
// it finds, or skips the file, or fails (#1732 review round 3).
//
// #1516: the file is opened so that reading it leaves its access time alone,
// where the OS allows it (O_NOATIME on Linux, for a file the process owns), so
// the upload doesn't make the file look just accessed to a later --auto-tier
// upload or resume.
//
// #1732 review round 3: on Linux, an open of a file another process holds a
// lease on waits for the lease to be broken (openLeasedRetry), and ctx ends
// the wait.
//
// mounts is the run's (#1732 review round 6), which the identity is read on.
func openContainedSourceFile(ctx context.Context, sourceDir, fullPath, scanned string, mounts *smbMounts) (*os.File, error) {
	return openSource(ctx, sourceDir, fullPath, scanned, true, mounts)
}

// probeContainedSourceFile is openContainedSourceFile for a read the upload
// can do without: the compression probe, and the shard estimate's samples. It
// doesn't wait for a lease to be broken (#1732 review round 3): a leased file
// is refused at once, and only the archive's read waits for it.
func probeContainedSourceFile(sourceDir, fullPath, scanned string, mounts *smbMounts) (*os.File, error) {
	return openSource(context.Background(), sourceDir, fullPath, scanned, false, mounts)
}

// openSource is openContainedSourceFile, waiting for a lease to be broken
// only when wait is set.
func openSource(ctx context.Context, sourceDir, fullPath, scanned string, wait bool, mounts *smbMounts) (*os.File, error) {
	f, err := openContained(ctx, sourceDir, fullPath, wait, mounts)
	if err != nil || scanned == "" {
		return f, err
	}
	id, err := openedIdentity(f, mounts)
	if err == nil && id != scanned {
		err = &identityChangedError{path: fullPath}
	}
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}

// identityChangedError is openSource's refusal of a file whose identity isn't
// the one the scan recorded (#1711 review): it, or a directory on its path,
// was replaced. A run leaves such a file out (#1766).
type identityChangedError struct{ path string }

// Error says the identity changed. #1732 review round 5: it said the file was
// replaced, and a network or FUSE file system can give the same file another
// identity. Round 6: it quotes its troubleshooting row's own text.
func (e *identityChangedError) Error() string {
	return fmt.Sprintf("refusing to read %q: its identity (%s) changed since the scan. It, or a directory on its "+
		"path, was replaced, as a rename does, or, on a network or FUSE file system, the file system gave the "+
		"same file another identity: see the troubleshooting row %q at %s", e.path, identityFields,
		identityChangedRow, troubleshootingURL)
}

// openContained is openSource without the identity check.
func openContained(ctx context.Context, sourceDir, fullPath string, wait bool, mounts *smbMounts) (*os.File, error) {
	if sourceDir == "" && mounts != nil && mounts.root != nil && mounts.root.Held() {
		// #2273 review: a run given no SourcePath reads below the root it
		// holds, as any other run does, and nothing by path.
		sourceDir = mounts.root.Path()
	}
	if sourceDir == "" {
		// #1711 review: no open by path. #1010: a non-regular file is still
		// refused before it is opened (a FIFO's open blocks).
		return openBelowRoot(ctx, filepath.Dir(fullPath), filepath.Base(fullPath), fullPath, wait, mounts)
	}

	rel, err := filepath.Rel(sourceDir, fullPath)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		return nil, fmt.Errorf("source file %q is outside source root %q", fullPath, sourceDir)
	}
	// #1711: os.Root refuses a link that escapes the root, but follows one that
	// stays in it, and only the last component was checked for one. So a
	// directory swapped for a link to an excluded one between the scan and the
	// open had the excluded file read, and archived, under the scanned name.
	// openBelowRoot follows no link below the root, in any component (the scan
	// follows none: FollowSymlinks is never set). The root itself may be one:
	// it is the source the user named. #2273: a run reads it through the
	// handle it opened on it (heldRoot), not by its path.
	return openBelowRoot(ctx, sourceDir, rel, fullPath, wait, mounts)
}

// heldRoot is the run's source root, held open (#2273), when dir is its
// path; nil for a run that holds no directory open (sourcefs.Root.Held),
// and for mounts nil or of a stage built outside a run, which read by path.
// A read below it opens the directory the run opened, so a directory on its
// path, or the root itself, swapped for a link since then isn't followed.
// #2273 review: a run that holds its root reads nothing of its source by
// path, so another directory is refused, where it was read by its path.
func (m *smbMounts) heldRoot(dir string) (*sourcefs.Root, error) {
	if m == nil || m.root == nil || !m.root.Held() {
		return nil, nil
	}
	if dir == "" || filepath.Clean(dir) != filepath.Clean(m.root.Path()) {
		return nil, notHeldError(dir, m.root)
	}
	return m.root, nil
}

// notHeldError is the refusal of a read of dir by its path in a run that
// holds its source root, r, open (#2273 review).
func notHeldError(dir string, r *sourcefs.Root) error {
	return fmt.Errorf("refusing to read %s by its path: the run reads its source through the directory it "+
		"holds open, %s (#2273)", dir, r.Path())
}

// openRunRoot opens the source root path for a read of the tree below it:
// the directory the run holds (heldRoot), opened again; by its path,
// following a link there (openScanRoot), only in a run that holds none.
func openRunRoot(path string, m *smbMounts) (scanDir, error) {
	r, err := m.heldRoot(path)
	if err != nil {
		return invalidScanDir, err
	}
	if r != nil {
		return r.Reopen()
	}
	return openScanRoot(path)
}

// walkSource is filepath.Walk(root, fn), read through the run's held root
// (#2273, sourcefs.Root.Walk); by path only in a run that holds none. The
// walk gives its paths as the root was opened, so root must be spelled as
// it was: a root spelled otherwise is refused (#2273 review), where it was
// walked by its path.
func walkSource(m *smbMounts, root string, fn filepath.WalkFunc) error {
	r, err := m.heldRoot(root)
	switch {
	case err != nil:
		return err
	case r == nil:
		return filepath.Walk(root, fn)
	case r.Path() != root:
		return notHeldError(root, r)
	}
	return r.Walk(fn)
}

// linkOnPathError is openBelowRoot's refusal of a link in the path: component,
// relative to the source root, is a symbolic link (or, on Windows, another
// reparse point) where the scan found a directory or the file.
func linkOnPathError(fullPath, component string) error {
	if component == "" {
		return notAFile(nil, "refusing to read %q: path is now a symlink (source-file TOCTOU)", fullPath)
	}
	return notAFile(nil, "refusing to read %q: %s on its path is now a symlink, so the file read would be another "+
		"one than the scan found (source-file TOCTOU)", fullPath, component)
}

// notAFileError is an open's refusal of a path the scan wouldn't find a
// file at (#2369 review round 2): a symbolic link, at the path or on it, a
// directory on it that is no longer one, or something other than a regular
// file. The scan skips each of these, so a resume's re-read takes a stored
// file that is now one as gone (recheckEntry), rather than warning that
// the run stores it again: nothing stores it. err is the error it wraps, if
// any.
type notAFileError struct {
	msg string
	err error
}

// Error is the refusal's message.
func (e *notAFileError) Error() string { return e.msg }

// Unwrap is the error the refusal wraps, or nil.
func (e *notAFileError) Unwrap() error { return e.err }

// notAFile is a *notAFileError wrapping err, with format's message.
func notAFile(err error, format string, args ...any) error {
	return &notAFileError{msg: fmt.Sprintf(format, args...), err: err}
}

// ensureRegularFile closes f and errors unless it is a regular file.
func ensureRegularFile(f *os.File, name string) error {
	st, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return err
	}
	if !st.Mode().IsRegular() {
		_ = f.Close()
		return notRegularFile(name, st.Mode())
	}
	return nil
}

// notRegularFile is the error for a source path that isn't a regular file.
func notRegularFile(name string, mode os.FileMode) error {
	return notAFile(nil, "refusing to read %q: not a regular file (%s)", name, mode.Type())
}

// troubleshootingURL is the troubleshooting guide, which explains the
// identity check's refusal, and identityChangedRow the text of its row there.
const (
	troubleshootingURL = "https://cargoship.app/reference/troubleshooting"
	identityChangedRow = "its identity (…) changed since the scan"
)

// Windows reparse tags: the bit that marks a link (a symbolic link, a junction
// or a mount point names another object), and IO_REPARSE_TAG_DEDUP, a file
// Windows Data Deduplication has optimized.
const (
	reparseTagNameSurrogate = 0x20000000
	ioReparseTagDedup       = 0x80000013
)

// The Windows file attributes the scan and the open judge a path's objects
// by: FILE_ATTRIBUTE_DIRECTORY and FILE_ATTRIBUTE_REPARSE_POINT.
const (
	fileAttributeDirectory    = 0x10
	fileAttributeReparsePoint = 0x400
)

// reparseIsLink reports whether a Windows reparse point with tag is a link,
// which neither the scan nor the open follows (#1732 review round 5): a name
// surrogate (IsReparseTagNameSurrogate: a symbolic link, a junction, a mount
// point), or one whose tag couldn't be read (0). Any other reparse point is
// what its attributes say: a OneDrive folder (0x9000601A) is a directory,
// which both read through, as Go's Lstat does.
func reparseIsLink(tag uint32) bool { return tag == 0 || tag&reparseTagNameSurrogate != 0 }

// windowsScanMode is the type the scan gives an object on Windows with attrs
// and, for a reparse point, tag: os.ModeSymlink for a link (reparseIsLink),
// os.ModeDir for a directory, and 0 for any other file. A reparse point that
// isn't a link and isn't a directory (a deduplicated or cloud file) is left
// for the open to judge.
func windowsScanMode(attrs, tag uint32) os.FileMode {
	switch {
	case attrs&fileAttributeReparsePoint != 0 && reparseIsLink(tag):
		return os.ModeSymlink
	case attrs&fileAttributeDirectory != 0:
		return os.ModeDir
	}
	return 0
}

// windowsPathDir is openBelowRoot's judgement, on Windows, of component
// (relative to the source root) on fullPath's path, opened with attrs and,
// for a reparse point, tag: nil to open the next one in it, or the refusal.
// It is windowsScanMode's rule (#1732 review round 5): every reparse point
// on the path was refused, so each file under a OneDrive folder, which the
// scan walks as a directory, failed the run.
func windowsPathDir(fullPath, component string, attrs, tag uint32) error {
	switch windowsScanMode(attrs, tag) {
	case os.ModeSymlink:
		return linkOnPathError(fullPath, component)
	case os.ModeDir:
		return nil
	}
	return notAFile(nil, "refusing to read %q: %s on its path is no longer a directory", fullPath, component)
}

// reparsePointError is openBelowRoot's refusal, on Windows, of the file
// fullPath, a reparse point with tag (#1732 review round 4). A link
// (reparseIsLink) is linkOnPathError. Any other reparse point was one at the
// scan, too, which leaves it for the open to judge, so the error says what it
// is rather than that it is "now a symlink". A directory on the path is
// windowsPathDir's.
func reparsePointError(fullPath string, tag uint32) error {
	switch {
	case reparseIsLink(tag):
		return linkOnPathError(fullPath, "")
	case tag == ioReparseTagDedup:
		return fmt.Errorf("refusing to read %q: it is a deduplicated file (Windows Data Deduplication), which "+
			"cargoship can't read safely; upload it from a copy on a volume without deduplication", fullPath)
	}
	return fmt.Errorf("refusing to read %q: it is a reparse point (tag 0x%08X), not a regular file cargoship can read safely",
		fullPath, tag)
}
