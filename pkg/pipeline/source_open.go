package pipeline

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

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
func openContainedSourceFile(ctx context.Context, sourceDir, fullPath, scanned string) (*os.File, error) {
	return openSource(ctx, sourceDir, fullPath, scanned, true)
}

// probeContainedSourceFile is openContainedSourceFile for a read the upload
// can do without: the compression probe, and the shard estimate's samples. It
// doesn't wait for a lease to be broken (#1732 review round 3): a leased file
// is refused at once, and only the archive's read waits for it.
func probeContainedSourceFile(sourceDir, fullPath, scanned string) (*os.File, error) {
	return openSource(context.Background(), sourceDir, fullPath, scanned, false)
}

// openSource is openContainedSourceFile, waiting for a lease to be broken
// only when wait is set.
func openSource(ctx context.Context, sourceDir, fullPath, scanned string, wait bool) (*os.File, error) {
	f, err := openContained(ctx, sourceDir, fullPath, wait)
	if err != nil || scanned == "" {
		return f, err
	}
	id, err := openedIdentity(f)
	if err == nil && id != scanned {
		err = fmt.Errorf("refusing to read %q: it isn't the file the scan found (it, or a directory on its path, "+
			"was replaced since the scan, as a rename does); upload it again", fullPath)
	}
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}

// openContained is openSource without the identity check.
func openContained(ctx context.Context, sourceDir, fullPath string, wait bool) (*os.File, error) {
	if sourceDir == "" {
		// #1711 review: no open by path. #1010: a non-regular file is still
		// refused before it is opened (a FIFO's open blocks).
		return openBelowRoot(ctx, filepath.Dir(fullPath), filepath.Base(fullPath), fullPath, wait)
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
	// it is the source the user named.
	return openBelowRoot(ctx, sourceDir, rel, fullPath, wait)
}

// linkOnPathError is openBelowRoot's refusal of a link in the path: component,
// relative to the source root, is a symbolic link (or, on Windows, another
// reparse point) where the scan found a directory or the file.
func linkOnPathError(fullPath, component string) error {
	if component == "" {
		return fmt.Errorf("refusing to read %q: path is now a symlink (source-file TOCTOU)", fullPath)
	}
	return fmt.Errorf("refusing to read %q: %s on its path is now a symlink, so the file read would be another "+
		"one than the scan found (source-file TOCTOU)", fullPath, component)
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
	return fmt.Errorf("refusing to read %q: not a regular file (%s)", name, mode.Type())
}

// Windows reparse tags: the bit that marks a link (a symbolic link, a junction
// or a mount point names another object), and IO_REPARSE_TAG_DEDUP, a file
// Windows Data Deduplication has optimized.
const (
	reparseTagNameSurrogate = 0x20000000
	ioReparseTagDedup       = 0x80000013
)

// reparsePointError is openBelowRoot's refusal, on Windows, of component
// (relative to the source root, or "" for the file itself) on fullPath's
// path, a reparse point with tag (#1732 review round 4). A link, or a tag
// that couldn't be read (0), is linkOnPathError. Any other reparse point was
// one at the scan, too, which leaves it for the open to judge, so the error
// says what it is rather than that it is "now a symlink".
func reparsePointError(fullPath, component string, tag uint32) error {
	switch {
	case tag == 0 || tag&reparseTagNameSurrogate != 0:
		return linkOnPathError(fullPath, component)
	case component != "":
		return fmt.Errorf("refusing to read %q: %s on its path is a reparse point (tag 0x%08X), not a directory "+
			"cargoship reads through", fullPath, component, tag)
	case tag == ioReparseTagDedup:
		return fmt.Errorf("refusing to read %q: it is a deduplicated file (Windows Data Deduplication), which "+
			"cargoship can't read safely; upload it from a copy on a volume without deduplication", fullPath)
	}
	return fmt.Errorf("refusing to read %q: it is a reparse point (tag 0x%08X), not a regular file cargoship can read safely",
		fullPath, tag)
}
