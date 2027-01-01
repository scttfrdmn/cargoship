package manifest

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
)

// writeDir is a directory a restore writes files in (writeDirs), relative
// to its destination: dir, which is there, and sub, the first directory
// under it that the restore makes on the way to a file's own, or "" when it
// writes files in dir itself.
type writeDir struct{ dir, sub string }

// writeDirs are the directories a restore of targets to destDir, which is
// there, writes their files in, each once. For each file it is the
// directory there nearest the file's: the file's own, or the one the
// restore makes the first of the file's missing directories in. Files the
// restore keeps under --skip-existing (SkippedTargets), and those it fails
// before it fetches anything (UnwritableTargets), are written nowhere, nor
// are those a newer version's name supersedes (fetched, #3185).
func (se *SelectiveExtractor) writeDirs(targets []string, destDir string) []writeDir {
	gone := make(map[string]bool)
	for _, t := range se.SkippedTargets(targets, destDir) {
		gone[t] = true
	}
	for _, r := range se.UnwritableTargets(targets, destDir) {
		gone[r.Target] = true
	}
	root := filepath.Clean(destDir)
	there := map[string]bool{root: true}
	isThere := func(d string) bool {
		ok, asked := there[d]
		if !asked {
			_, err := os.Lstat(d)
			ok = err == nil
			there[d] = ok
		}
		return ok
	}
	seen := make(map[writeDir]bool)
	var dirs []writeDir
	entries := se.fetched(destDir, se.resolveEntries(targets))
	for i, t := range targets {
		e := entries[i]
		if e == nil || gone[t] {
			continue
		}
		out, err := se.restorePath(destDir, e.Path)
		if err != nil {
			continue // BatchRestore's to report
		}
		d, sub := filepath.Dir(out), ""
		for d != root && !isThere(d) {
			d, sub = filepath.Dir(d), d
		}
		w := writeDir{dir: relTo(root, d), sub: relTo(root, sub)}
		if !seen[w] {
			seen[w] = true
			dirs = append(dirs, w)
		}
	}
	return dirs
}

// relTo is path relative to root, which holds it, or "" for "".
func relTo(root, path string) string {
	if path == "" {
		return ""
	}
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return path
	}
	return rel
}

// writeRefusal is RestoreRefusal's refusal of a restore of targets to
// destDir, which is there, for a directory it writes files in that it
// can't (#2459): it tries, as the restore does, in each (writeDirs). In a
// directory there it creates a file, of the name of a restore's temporary
// file, and removes it, as the restore writes each file to one and renames
// it into place (atomicFile). Where it makes a directory first, it makes
// that one, as the restore names it, and does so there, then removes it.
// An ACL or a privilege, as on Windows, is honoured as it is for the
// restore, which a directory's mode bits alone don't say. A file it can't
// remove is a refusal too, with where it is left: the restore couldn't
// rename its own. left is the error of the removal of a directory it made
// that it couldn't, which a refusal says, and which, when the restore goes
// ahead, makes it again.
func (se *SelectiveExtractor) writeRefusal(targets []string, destDir string) (left, err error) {
	dirs := se.writeDirs(targets, destDir)
	if len(dirs) == 0 {
		return nil, nil
	}
	root, err := os.OpenRoot(destDir)
	if err != nil {
		return nil, fmt.Errorf("open destination directory: %w", err)
	}
	defer func() { _ = root.Close() }()
	for _, w := range dirs {
		if w.sub == "" {
			if err := probeWrite(root, destDir, w.dir); err != nil {
				return left, err
			}
			continue
		}
		made := true
		if err := root.Mkdir(w.sub, 0o755); errors.Is(err, fs.ErrExist) {
			made = false // made since writeDirs looked: the restore writes in it
		} else if err != nil {
			return left, fmt.Errorf("create destination directory: %w",
				&fs.PathError{Op: "mkdir", Path: filepath.Join(destDir, w.sub), Err: errOf(err)})
		}
		err := probeWrite(root, destDir, w.sub)
		if made {
			if rerr := root.Remove(w.sub); rerr != nil && left == nil {
				left = &fs.PathError{Op: "remove", Path: filepath.Join(destDir, w.sub), Err: errOf(rerr)}
			}
		}
		if err != nil {
			return left, err
		}
	}
	return left, nil
}

// probeWrite creates a file in dir, under root, whose directory is
// destDir, and removes it: the refusal of a restore that can't, or nil.
func probeWrite(root *os.Root, destDir, dir string) error {
	var suffix [12]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		return fmt.Errorf("write in destination directory %s: temporary name: %w", filepath.Join(destDir, dir), err)
	}
	name := filepath.Join(dir, restoreTempPrefix+hex.EncodeToString(suffix[:])+".tmp")
	f, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("write in destination directory %s: %w", filepath.Join(destDir, dir), errOf(err))
	}
	cerr := f.Close()
	if err := root.Remove(name); err != nil {
		return fmt.Errorf("write in destination directory %s: a file created there can't be removed, and the restore "+
			"renames each file it writes there, which takes the same right: %w (%s is left there)",
			filepath.Join(destDir, dir), errOf(err), filepath.Join(destDir, name))
	}
	if cerr != nil {
		return fmt.Errorf("write in destination directory %s: %w", filepath.Join(destDir, dir), errOf(cerr))
	}
	return nil
}

// errOf is err's own error, past the path an *fs.PathError names.
func errOf(err error) error {
	var pe *fs.PathError
	if errors.As(err, &pe) {
		return pe.Err
	}
	return err
}

// writeIf and mkdirIf are what a ConditionalRefusal of a directory a dry
// run's check, which may be stricter than the restore's, finds a restore
// can't write in, or make a directory in, is made for (dryRunWriteRefusal).
const (
	writeIf = "no ACL or privilege lets the restore write files there"
	mkdirIf = "no ACL or privilege lets the restore create directories there"
)

// dryRunWriteRefusal is what a dry run can say of writeRefusal's refusal of
// a restore of targets to destDir, without writing there (#2459). It asks
// canWriteThrough of each directory the restore writes files in, or makes
// one in (writeDirs): writeRefusal writes through os.Root, which opens each
// directory on the way for reading (#2504). EACCES where that check is the
// kernel's own, and any other error, as EROFS, is the refusal, and EACCES
// elsewhere, as an ACL or a privilege can let the restore write where the
// check says it can't, is a *ConditionalRefusal. A destDir that isn't there
// is made by the restore, which writes in it, or refused (destDirRefusal).
// On Windows, where no dry run reads a directory's ACL, it finds none.
func (se *SelectiveExtractor) dryRunWriteRefusal(targets []string, destDir string) error {
	if info, err := os.Stat(destDir); err != nil || !info.IsDir() {
		return nil
	}
	var may *ConditionalRefusal
	for _, w := range se.writeDirs(targets, destDir) {
		dir := filepath.Join(destDir, w.dir)
		definite, err := canWriteThrough(destDir, dir)
		if err == nil {
			continue
		}
		refusal, ifs := fmt.Errorf("write in destination directory %s: %w", dir, err), writeIf
		if w.sub != "" {
			refusal, ifs = fmt.Errorf("create destination directory: %w",
				&fs.PathError{Op: "mkdir", Path: filepath.Join(destDir, w.sub), Err: err}), mkdirIf
		}
		if definite || !errors.Is(err, syscall.EACCES) {
			return refusal
		}
		if may == nil {
			may = &ConditionalRefusal{If: ifs, Err: refusal}
		}
	}
	if may != nil {
		return may
	}
	return nil
}

// DryRunRetrievalRefusal is DryRunRefusal for a restore that requests a
// Glacier retrieval first. RestoreRefusal, which such a restore asks before
// it does, refuses one whose files can't be written too (writeRefusal,
// #2459), which BatchRestore doesn't: it fails each file then. So this is
// DryRunRefusal's refusal, and where that is none, or one made only for
// some answers, the one of the files' writes (dryRunWriteRefusal) next.
func (se *SelectiveExtractor) DryRunRetrievalRefusal(targets []string, destDir string) error {
	return thenRefusal(se.DryRunRefusal(targets, destDir), func() error { return se.dryRunWriteRefusal(targets, destDir) })
}

// thenRefusal is a dry run's refusal of a restore that is refused for
// first, as DryRunRefusal returns one, and otherwise for next's. A refusal
// first makes whatever the answers is the restore's. Where first is none,
// it is next's. Where first is made for some answers only, a refusal next
// makes whatever they are is a reason in every case, as DryRunRefusal gives
// one (the #2448 review, round 3, N1c), and one next makes for some is the
// last of first's Otherwise (N1a).
func thenRefusal(first error, next func() error) error {
	var may *ConditionalRefusal
	if first != nil && !errors.As(first, &may) {
		return first
	}
	err := next()
	var mayNext *ConditionalRefusal
	switch {
	case first == nil:
		return err
	case err == nil:
		return first
	case !errors.As(err, &mayNext):
		return err
	}
	return withOtherwise(may, mayNext)
}

// withOtherwise is a copy of c with next as the Otherwise of its last.
func withOtherwise(c, next *ConditionalRefusal) *ConditionalRefusal {
	cp := *c
	if cp.Otherwise == nil {
		cp.Otherwise = next
	} else {
		cp.Otherwise = withOtherwise(cp.Otherwise, next)
	}
	return &cp
}
