package cmd

import (
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/scttfrdmn/cargoship/internal/termsafe"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// maxListedCopies caps the copies a dry run, list and verify name one by
// one, as RestoreStats.Copies caps a restore's.
const maxListedCopies = 20

// keepCopyUsage returns err as a usage error, exit 2, when it refuses a
// --keep-copy that names no copy of a file the restore holds under two
// spellings of its source root, or two copies of one (manifest.ErrKeepCopy,
// #2017 review round 2): a mistake in the invocation, not a failed restore.
func keepCopyUsage(err error) error {
	if errors.Is(err, manifest.ErrKeepCopy) && !errors.Is(err, ErrUsage) {
		return fmt.Errorf("%w: %w", ErrUsage, err)
	}
	return err
}

// copiesPlan is what a restore does with the files it holds under two or
// more spellings of their source root (#1972), decided before it requests
// or writes anything (manifest.CheckKeepCopies, #2017 review round 2): the
// notes of the copies it leaves out, or its refusal, which wraps
// manifest.ErrTwoCopies.
type copiesPlan struct {
	leftOut []string
	refusal error
}

// planCopies decides the copies of a restore of targets through se, as its
// restore will. A --keep-copy that names no copy, or two copies of one
// file, is a usage error, returned as err. A refusal of copies that no
// --keep-copy chooses between is the plan's: a restore returns it before it
// requests a Glacier retrieval or saves a job, and a dry run reports it.
func planCopies(se *manifest.SelectiveExtractor, targets []string) (copiesPlan, error) {
	left, err := se.CheckKeepCopies(targets)
	switch {
	case errors.Is(err, manifest.ErrKeepCopy):
		return copiesPlan{}, keepCopyUsage(err)
	case err != nil:
		return copiesPlan{refusal: err}, nil
	}
	return copiesPlan{leftOut: left}, nil
}

// print says on w what a dry run found its restore would do with the
// copies: refuse, or write one copy of each file and leave the others out,
// each on one line where w is terminal-safe (#2938, termsafe.LineFor).
func (p copiesPlan) print(w io.Writer) {
	if p.refusal != nil {
		_, _ = fmt.Fprintf(w, "⚠️  Would refuse: %s\n", p.refusalReason())
		return
	}
	if len(p.leftOut) == 0 {
		return
	}
	_, _ = fmt.Fprintf(w, "⚠️  Would write one copy of each, leaving out %d copy(ies) of files a version records under two "+
		"spellings of its source root:\n", len(p.leftOut))
	for i, c := range p.leftOut {
		if i == maxListedCopies {
			_, _ = fmt.Fprintf(w, "     and %d more\n", len(p.leftOut)-i)
			break
		}
		_, _ = fmt.Fprintf(w, "     %s\n", termsafe.LineFor(w, c))
	}
}

// refusalReason is the plan's refusal without its "refusing to restore: ".
func (p copiesPlan) refusalReason() string {
	return refusalReason(p.refusal)
}

// refusalReason is err, a refusal of a whole restore, without the
// "refusing to restore: " each of the manifest's begins with
// (manifest.ErrTwoCopies, ErrOutputCollision, ErrSupersededNames,
// ErrExistingFiles).
func refusalReason(err error) string {
	return strings.TrimPrefix(err.Error(), manifest.ErrTwoCopies.Error()+": ")
}

// addTo sets a --json dry run's fields for the plan in out: copies_left_out,
// as the restore's result reports it, and would_refuse, the refusal's
// reason, when the restore would refuse.
func (p copiesPlan) addTo(out map[string]any) {
	out["copies_left_out"] = len(p.leftOut)
	if p.refusal != nil {
		out["would_refuse"] = p.refusalReason()
	}
}

// spelledCopiesNote is what list and verify say on stderr of the files that
// upload uploadID's dataset records under two or more spellings of its
// source root (#2017 review round 2), as #1713's warning names its roots:
// each file, its copies, and whether a restore writes one or refuses it
// unless --keep-copy names one; "" when there are none. It changes no exit
// code. w is where it is printed: each file's line is one line where w is
// terminal-safe (#2938, termsafe.LineFor).
func spelledCopiesNote(w io.Writer, uploadID string, copies []manifest.SpelledCopies) string {
	if len(copies) == 0 {
		return ""
	}
	var b strings.Builder
	_, _ = fmt.Fprintf(&b, "⚠️  Upload %s records %s under two spellings of its source root, as a v0.51.1 dataset prune of a "+
		"chain whose root changed case writes a version (#1972):\n", uploadID, filesCount(len(copies)))
	for i, c := range copies {
		if i == maxListedCopies {
			_, _ = fmt.Fprintf(&b, "     and %d more\n", len(copies)-i)
			break
		}
		_, _ = fmt.Fprintf(&b, "     %s\n", termsafe.LineFor(w, c.Note()))
	}
	return b.String()
}

// spelledCopiesJSON is an entry of `list --json`'s root_spelling_copies
// (#2017 review round 2), a file the dataset records under two or more
// spellings of its source root, as the note on stderr says it: where a
// restore writes it, the path each copy records, and the copy a restore
// writes, or restore_refused when it refuses without a --keep-copy.
type spelledCopiesJSON struct {
	Path           string   `json:"path"`
	Copies         []string `json:"copies"`
	RestoresCopy   string   `json:"restores_copy,omitempty"`
	RestoreRefused bool     `json:"restore_refused"`
}

// spelledCopiesAsJSON is copies as root_spelling_copies; nil when there
// are none, so the field is left out.
func spelledCopiesAsJSON(copies []manifest.SpelledCopies) []spelledCopiesJSON {
	var out []spelledCopiesJSON
	for _, c := range copies {
		out = append(out, spelledCopiesJSON{Path: c.Path, Copies: c.Copies, RestoresCopy: c.Written, RestoreRefused: c.Written == ""})
	}
	return out
}
