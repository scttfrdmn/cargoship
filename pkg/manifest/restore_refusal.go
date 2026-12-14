package manifest

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// RestoreRefusal is the error BatchRestore would refuse a restore of
// targets to destDir with before it writes anything, or nil (#2128). These
// refusals are:
//   - two files restored to one output path (#908), including two names
//     that a volume making 8.3 short names opens as one file (#2071);
//   - a file restored at a path that other files are restored under
//     (#2235);
//   - an older version's name for a newer version's file, without
//     SetNewestNameWins (#1043);
//   - under the default policy, files already there (#915).
//
// It also returns an error that keeps BatchRestore from opening destDir.
//
// A restore asks it before it requests a Glacier retrieval, which is paid,
// or waits on one, so that a restore it would refuse requests none. It
// decides as BatchRestore does, with the same checks of the destination. If
// destDir isn't there, it creates it, and each missing parent, as
// BatchRestore would, and probes the destination's volume with files that
// it removes, as BatchRestore does (caseInsensitive, normalizationInsensitive,
// makesShortNames). It writes nothing else. It removes each directory it
// created, if that is still empty, whatever it returns. It returns ctx's
// error, if ctx is done, before it looks and after.
func (se *SelectiveExtractor) RestoreRefusal(ctx context.Context, targets []string, destDir string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	made, err := makeDestDirs(destDir)
	defer removeMadeDirs(made)
	if err != nil {
		return err
	}
	if _, err := se.batchRestore(ctx, targets, destDir, true); err != nil {
		return err
	}
	return ctx.Err()
}

// madeDir is a directory makeDestDirs created, as it found it then.
type madeDir struct {
	path string
	info os.FileInfo
}

// makeDestDirs creates dir and each missing parent, as destRoot's MkdirAll
// would, and returns the ones it created, a parent first. A directory that
// was already there, or that another process creates first, isn't one of
// them.
func makeDestDirs(dir string) ([]madeDir, error) {
	var missing []string
	for d := filepath.Clean(dir); ; d = filepath.Dir(d) {
		if _, err := os.Stat(d); !errors.Is(err, fs.ErrNotExist) {
			break // there, or not ours to make: destRoot reports why
		}
		missing = append(missing, d)
		if filepath.Dir(d) == d {
			break
		}
	}
	var made []madeDir
	for i := len(missing) - 1; i >= 0; i-- {
		err := os.Mkdir(missing[i], 0o755)
		if errors.Is(err, fs.ErrExist) {
			continue // another process made it
		}
		if err != nil {
			return made, fmt.Errorf("create destination directory: %w", err)
		}
		info, err := os.Lstat(missing[i])
		if err != nil {
			return made, fmt.Errorf("create destination directory: %w", err)
		}
		// On Windows, Lstat records only the path, and SameFile reads the
		// file's ID by that path the first time it is called, so at removal
		// both sides would be what is there then (#2128 review). This reads
		// it now. One whose ID can't be read can't be told apart later, so
		// it isn't recorded, and stays.
		if !os.SameFile(info, info) {
			continue
		}
		made = append(made, madeDir{missing[i], info})
	}
	return made, nil
}

// removeMadeDirs removes the directories makeDestDirs made, the deepest
// first, each only while it is still the directory made, and empty. Where
// one isn't, the ones above it are left too.
func removeMadeDirs(made []madeDir) {
	for i := len(made) - 1; i >= 0; i-- {
		info, err := os.Lstat(made[i].path)
		if err != nil || !info.IsDir() || !os.SameFile(info, made[i].info) {
			return
		}
		if entries, err := os.ReadDir(made[i].path); err != nil || len(entries) > 0 {
			return
		}
		if os.Remove(made[i].path) != nil {
			return
		}
	}
}
