package manifest

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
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
//
// #2459: and, as it is asked before a retrieval, it refuses one more
// restore, which BatchRestore doesn't, as it pays for nothing before it
// fails each file: one whose files are written in a directory there that
// they can't be, or in one made there. It tries as the restore does
// (writeRefusal), leaving nothing. A refusal says which directory it made
// is left, as it couldn't remove it, as an ACL that lets a directory be
// made there and none be removed leaves it. #2490, the #2523 review, F1:
// where it doesn't refuse the restore, it says so on its warnings
// (leftDir): the restore makes the directory too, but `restore jobs
// check`, and a Glacier restore without --wait, don't restore.
func (se *SelectiveExtractor) RestoreRefusal(ctx context.Context, targets []string, destDir string) (err error) {
	if err := ctx.Err(); err != nil {
		return err
	}
	made, err := makeDestDirs(destDir)
	var left error
	defer func() {
		if rerr := removeMadeDirs(made); left == nil {
			left = rerr
		}
		switch {
		case left == nil:
		case err != nil:
			err = fmt.Errorf("%w; a directory it made to check is left there, as it couldn't be removed: %v", err, left)
		default:
			se.leftDir(left)
		}
	}()
	if err != nil {
		return err
	}
	if _, err := se.batchRestore(ctx, targets, destDir, true); err != nil {
		return err
	}
	if left, err = se.writeRefusal(targets, destDir); err != nil {
		return err
	}
	return ctx.Err()
}

// leftDir says on se's warnings that left, the error of a directory
// RestoreRefusal made to check the destination and couldn't remove, left
// it there, naming it, escaped, and why (#2490, the #2523 review, F1).
func (se *SelectiveExtractor) leftDir(left error) {
	path, why := "", left
	var pe *fs.PathError
	if errors.As(left, &pe) {
		path, why = pe.Path, pe.Err
	}
	_, _ = fmt.Fprintf(se.warnings(), "⚠️  Couldn't remove %q, a directory made to check the restore's destination, so it "+
		"is left there (%v): the restore makes it too; otherwise %s\n", path, why, deleteLeftOnce)
}

// ConditionalRefusal is a refusal of a whole restore that DryRunRefusal
// finds the restore makes for some of the answers its probes of the
// destination can give, and not for others (#2146).
type ConditionalRefusal struct {
	// If is the answers it is made for, as "the destination ignores case".
	If string
	// Err is the refusal, as RestoreRefusal returns it for those answers.
	Err error
	// Otherwise is the refusal the restore may make when If doesn't hold,
	// nil for none (the #2448 review, round 3, N1a): a destination the
	// restore may not be able to create is one, and if it can, it may
	// refuse the files for the answers of its probes.
	Otherwise *ConditionalRefusal
}

func (e *ConditionalRefusal) Error() string {
	if e.Otherwise != nil {
		return fmt.Sprintf("if %s, %v; otherwise, %v", e.If, e.Err, e.Otherwise)
	}
	return fmt.Sprintf("if %s, %v", e.If, e.Err)
}

// Unwrap is the refusal. A ConditionalRefusal isn't one: a restore given
// the other answers isn't refused.
func (e *ConditionalRefusal) Unwrap() error { return e.Err }

// DryRunRefusal is what a dry run can say of RestoreRefusal's refusal of a
// restore of targets to destDir without writing anything at destDir
// (#2146). RestoreRefusal decides some refusals by its probes of the
// destination, which write files there (collisionsProbing), and a dry run
// writes nothing there (#2112). So this decides as RestoreRefusal does for
// each answer the probes can give: whether the destination ignores case,
// and Unicode normalization, and, on Windows, whether its volume makes 8.3
// short names. It returns the refusal made for every answer, as
// RestoreRefusal makes it on a destination that does none of these; or a
// *ConditionalRefusal, one made for some answers, with the fewest of these
// it is made for; or nil, when none refuses the restore.
//
// It looks at destDir as it is, and only reads: files already there
// (#915), and what else the existing-file policy decides by, are found as
// the restore finds them. A destDir that isn't there is neither made nor
// probed: the restore makes it empty, so it holds no file already there.
// One the restore can't make, or that is there and isn't a directory,
// refuses the restore first, as RestoreRefusal refuses it (destDirRefusal).
// One it may not be able to make, in a directory that a check stricter
// than mkdir's finds can't be written to, is a *ConditionalRefusal. Then
// the rest is what the restore refuses for wherever it can make it (the
// #2448 review, round 3): a refusal made whatever the probes answer is
// returned, which is a reason in every case (N1c), and one made for some
// of their answers is the ConditionalRefusal's Otherwise (N1a). One that
// can't be opened for another reason refuses it too, as it does
// BatchRestore, perhaps for a reason worded otherwise.
func (se *SelectiveExtractor) DryRunRefusal(targets []string, destDir string) error {
	if len(targets) == 0 {
		return nil
	}
	var mayDest *ConditionalRefusal
	if err := destDirRefusal(destDir); err != nil && !errors.As(err, &mayDest) {
		return err
	}
	err := se.answersRefusal(targets, destDir)
	var may *ConditionalRefusal
	switch {
	case mayDest == nil:
		return err
	case err == nil:
		return mayDest // the restore makes destDir first
	case !errors.As(err, &may):
		return err // refused whatever: for this, wherever it can make destDir
	}
	return &ConditionalRefusal{If: mayDest.If, Err: mayDest.Err, Otherwise: may}
}

// answersRefusal is DryRunRefusal's decision for each answer the probes of
// destDir can give, past destDir's own refusal (destDirRefusal).
func (se *SelectiveExtractor) answersRefusal(targets []string, destDir string) error {
	root, err := os.OpenRoot(destDir)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		// root is nil: the restore makes destDir, empty
	case err != nil:
		return fmt.Errorf("open destination directory: %w", err)
	default:
		defer func() { _ = root.Close() }()
	}
	entries := make([]*FileEntry, len(targets))
	for i, target := range targets {
		entries[i] = se.resolveEntry(target)
	}
	// The policy's decision depends on the answers only by the names
	// superseded, so it is made once for each set of them.
	existing := map[string]error{}
	decide := func(a probeAnswer) error {
		superseded, _, err := se.outputCollisions(destDir, entries, a.fold, a.foldNorm, a.shortNamesAnswer(), assumedAnswers{})
		if err != nil {
			return err
		}
		if len(superseded) > 0 && !se.newestNameWins {
			return supersededError(superseded)
		}
		if root == nil {
			return nil
		}
		key := strings.Join(slices.Sorted(maps.Keys(superseded)), "\x00")
		if err, ok := existing[key]; ok {
			return err
		}
		// #3163: one with no object fails first, as not stored (stored, the #3175 review).
		_, _, err = se.existingDecided(root, destDir, withoutSuperseded(stored(entries), superseded))
		existing[key] = err
		return err
	}
	var first error
	var may *ConditionalRefusal
	var mayAnswers int
	every := true
	for i, a := range probeAnswers() {
		err := decide(a)
		if i == 0 {
			first = err
		}
		if err == nil {
			every = false
			continue
		}
		if may == nil || a.count() < mayAnswers {
			may, mayAnswers = &ConditionalRefusal{If: a.String(), Err: err}, a.count()
		}
	}
	switch {
	case every:
		return first
	case may != nil:
		return may
	}
	return nil
}

// probeAnswer is an answer a restore's probes of its destination can give
// (collisionsProbing): whether it ignores case (fold) and Unicode
// normalization (foldNorm), and whether its volume makes 8.3 short names.
type probeAnswer struct{ fold, foldNorm, shortNames bool }

// probeAnswers are the answers a restore's probes can give, the one of a
// destination that does none of what they ask first. Only a restore on
// Windows asks whether the volume makes short names (shortNamesProbe).
func probeAnswers() []probeAnswer {
	shortNames := []bool{false}
	if runtime.GOOS == "windows" {
		shortNames = append(shortNames, true)
	}
	var answers []probeAnswer
	for _, fold := range []bool{false, true} {
		for _, foldNorm := range []bool{false, true} {
			for _, short := range shortNames {
				answers = append(answers, probeAnswer{fold, foldNorm, short})
			}
		}
	}
	return answers
}

// shortNamesAnswer is a's answer as outputCollisions asks it: nil, as off
// Windows, for a volume that makes no short names.
func (a probeAnswer) shortNamesAnswer() func() (bool, error) {
	if !a.shortNames {
		return nil
	}
	return func() (bool, error) { return true, nil }
}

// count is how many of what the probes ask a's destination does.
func (a probeAnswer) count() int {
	n := 0
	for _, yes := range []bool{a.fold, a.foldNorm, a.shortNames} {
		if yes {
			n++
		}
	}
	return n
}

// String says what a's destination does, as "the destination ignores
// case".
func (a probeAnswer) String() string {
	var ignored []string
	if a.fold {
		ignored = append(ignored, "case")
	}
	if a.foldNorm {
		ignored = append(ignored, "Unicode normalization")
	}
	var does []string
	if len(ignored) > 0 {
		does = append(does, "ignores "+strings.Join(ignored, " and "))
	}
	if a.shortNames {
		does = append(does, "makes 8.3 short names")
	}
	if len(does) == 0 {
		does = append(does, "keeps case and Unicode normalization")
		if runtime.GOOS == "windows" {
			does = append(does, "makes no 8.3 short names")
		}
	}
	return "the destination " + strings.Join(does, ", and ")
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

// unmakeableIf is what a ConditionalRefusal of a destination that a check
// stricter than mkdir's finds can't be made is made for (destDirRefusal).
const unmakeableIf = "no ACL or privilege lets the restore create the destination there"

// destDirRefusal is RestoreRefusal's refusal of destDir itself, which it
// makes before it decides anything else, found without making anything
// (#2146 review, I1 and N3); or nil, for a directory there or one the
// restore can make. RestoreRefusal makes destDir, and each missing parent
// (makeDestDirs), and then destRoot's os.MkdirAll finds it a directory.
// So this refuses, with their wording:
//   - a destDir that isn't there, when the directory makeDestDirs would
//     make it in can't be written to (canMakeIn), as its first os.Mkdir
//     fails. Where a check that may be stricter than mkdir's says only
//     that it can't be written to (EACCES), that is a *ConditionalRefusal:
//     macOS's asks for the right to add a file there too, which mkdir
//     doesn't, so an ACL that grants only adding a subdirectory makes it
//     stricter (the #2448 review, round 2, R1), and access(2), which Linux
//     checks by without faccessat2, asks it of the real IDs (round 3, N2).
//     Linux's faccessat2 is mkdir's own check, so its EACCES isn't (N1b);
//   - a destDir that is, or is under, a symlink to nothing, which os.Stat
//     takes for one that isn't there: makeDestDirs takes os.Mkdir's EEXIST
//     for a directory another process made, and the next os.Mkdir, or
//     os.MkdirAll, fails (R2);
//   - a destDir, or a parent of it, that is there and isn't a directory,
//     or in a directory that can't be searched, as os.MkdirAll does
//     (mkdirAllRefusal, R3).
//
// A destDir that can't be looked at for another reason is left to the
// caller's os.OpenRoot.
func destDirRefusal(destDir string) error {
	var top, below string // the first directory makeDestDirs makes, if any, and the next
	for d := filepath.Clean(destDir); ; d = filepath.Dir(d) {
		if _, err := os.Stat(d); !errors.Is(err, fs.ErrNotExist) {
			break
		}
		below, top = top, d
		if filepath.Dir(d) == d {
			return nil
		}
	}
	refused := func(path string, err error) error {
		return fmt.Errorf("create destination directory: %w", &fs.PathError{Op: "mkdir", Path: path, Err: err})
	}
	switch _, err := os.Lstat(top); {
	case top == "":
		if err := mkdirAllRefusal(destDir); err != nil {
			return fmt.Errorf("create destination directory: %w", err)
		}
		return nil
	case err == nil && below == "": // destDir is a symlink to nothing: os.MkdirAll's os.Mkdir of it
		return refused(destDir, syscall.EEXIST)
	case err == nil: // top is: makeDestDirs's next os.Mkdir, through it
		return refused(below, syscall.ENOENT)
	}
	in := filepath.Dir(top)
	if info, err := os.Stat(in); err == nil && !info.IsDir() {
		return refused(top, syscall.ENOTDIR) // only on Windows, where a path under a file is one that isn't there
	}
	switch definite, err := canMakeIn(in); {
	case errors.Is(err, syscall.EACCES) && !definite:
		return &ConditionalRefusal{If: unmakeableIf, Err: refused(top, err)}
	case err != nil:
		return refused(top, err)
	}
	return nil
}

// mkdirAllRefusal is the error os.MkdirAll(path) gives when path, or a
// parent of it, is there and isn't a directory, or is in a directory that
// can't be searched, found as it finds it, through path's own parents,
// without making anything; or nil.
func mkdirAllRefusal(path string) error {
	info, err := os.Stat(path)
	if err == nil {
		if info.IsDir() {
			return nil
		}
		return &fs.PathError{Op: "mkdir", Path: path, Err: syscall.ENOTDIR}
	}
	i := len(path) - 1
	for i >= 0 && os.IsPathSeparator(path[i]) {
		i--
	}
	for i >= 0 && !os.IsPathSeparator(path[i]) {
		i--
	}
	if parent := path[:max(i, 0)]; len(parent) > len(filepath.VolumeName(path)) {
		if err := mkdirAllRefusal(parent); err != nil {
			return err
		}
	}
	if errors.Is(err, syscall.EACCES) {
		// Its parent is a directory, which os.MkdirAll then makes it in,
		// and can't search, as os.Stat found.
		return &fs.PathError{Op: "mkdir", Path: path, Err: syscall.EACCES}
	}
	return nil
}

// removeMadeDirs removes the directories makeDestDirs made, the deepest
// first, each only while it is still the directory made, and empty. Where
// one isn't, the ones above it are left too. It returns the error of a
// removal that failed, as one under an ACL that lets a directory be made
// and none be removed does (#2459), and nil when none did.
func removeMadeDirs(made []madeDir) error {
	for i := len(made) - 1; i >= 0; i-- {
		info, err := os.Lstat(made[i].path)
		if err != nil || !info.IsDir() || !os.SameFile(info, made[i].info) {
			return nil
		}
		if entries, err := os.ReadDir(made[i].path); err != nil || len(entries) > 0 {
			return nil
		}
		if err := os.Remove(made[i].path); err != nil {
			return err
		}
	}
	return nil
}
