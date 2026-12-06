package pipeline

import (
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
// scan recorded for the file (scanIdentity: device and inode, or volume and
// file ID on Windows), and a file opened that has another is refused. "" skips
// the check, for a read of a file no scan found (the shard estimate's
// samples).
//
// #1516: the file is opened so that reading it leaves its access time alone,
// where the OS allows it (O_NOATIME on Linux, for a file the process owns), so
// the upload doesn't make the file look just accessed to a later --auto-tier
// upload or resume.
func openContainedSourceFile(sourceDir, fullPath, scanned string) (*os.File, error) {
	f, err := openContained(sourceDir, fullPath)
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

// openContained is openContainedSourceFile without the identity check.
func openContained(sourceDir, fullPath string) (*os.File, error) {
	if sourceDir == "" {
		// #1711 review: no open by path. #1010: a non-regular file is still
		// refused before it is opened (a FIFO's open blocks).
		return openBelowRoot(filepath.Dir(fullPath), filepath.Base(fullPath), fullPath)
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
	return openBelowRoot(sourceDir, rel, fullPath)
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
