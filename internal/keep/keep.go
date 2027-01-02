// Package keep is the one rule of what a write over, or a removal of, a
// record of local state keeps (#3170 review, rounds 3 and 4): a local
// resume state and the parent snapshot beside it (pkg/resume), a restore
// job (pkg/restore), and a manifest cache's records, its entries, pending
// versions, last scans and versions found rewritten (pkg/manifestcache).
//
// Each write over one, and each removal of one, goes through a Record. It
// reads the record first, with every check a read of it makes, and what
// that read finds (ClassOf) and the record's kind (Kinds) decide what is
// kept:
//
//   - Sound, or none: the write or the removal runs.
//   - Newer, one a later release wrote, and Unreadable, one the file system
//     won't give up: kept as it is, whatever the kind. A later release, or
//     the user, may need it, and nothing that writes over it can tell.
//   - Older, this release's own older form, and Damaged, one this release
//     wrote that doesn't decode, or one with no floor mark that isn't
//     whole: kept as it is, for a record of KindState, which holds what
//     the store doesn't; replaced, for one of KindCache, whose loss costs
//     only time and bytes, but only by a sound replacement
//     (Record.ReplaceSound, Record.RemoveSound), and the replacement is
//     said (the note each returns).
//   - One a release before v0.58.0 wrote (floor.ErrBelow) is Older by
//     class, but kept as it is, of every kind: the format floor refuses it
//     (#3166, CS-13(b)), and it is never written over or removed on that
//     account. Its way on, the floor's, is the user's to take.
//
// Round 3's rule kept every record a read refused, of every kind, and so
// removed the self-healing of this release's own cache: a torn manifest
// cache entry made a write-only writer start a new dataset every cycle.
//
// The guard, guard_test.go, fails on a write over or a removal of such a
// record anywhere but through a Record, on a Record whose Name the table
// of kinds doesn't list, and on a discarded error of an owner's write.
package keep

import (
	"errors"
	"fmt"
	"io/fs"
	"os"

	"github.com/scttfrdmn/cargoship/internal/floor"
)

// Class is what a read of a record of local state finds (#3170 review,
// round 4, rule A), by the error it returns (ClassOf).
type Class int

const (
	// Sound is a record the read finds sound.
	Sound Class = iota
	// Absent is none: the read's error wraps fs.ErrNotExist.
	Absent
	// Newer is one a later release wrote: its floor mark says so
	// (floor.ErrNewer), even where its body doesn't decode.
	Newer
	// Older is an older form of the record: this release's own, one the
	// read tags ErrOlder, an older schema or view state, or one with this
	// release's floor mark that lacks a key every record of its kind this
	// release writes records; or one a release before v0.58.0 wrote
	// (floor.ErrBelow), which no sound replacement writes over or removes
	// (heals): the format floor refuses it (#3166, CS-13(b)).
	Older
	// Damaged is one the read tags ErrDamaged: this release's floor mark
	// with a body that doesn't decode or doesn't check, or no floor mark
	// and no decodable body. Every release since v0.58.0 writes the mark, so
	// what has none, and isn't whole, is no later release's (#3112 keeps
	// that so).
	Damaged
	// Unreadable is any other: one a permission or an I/O error keeps
	// unread, and any read error not tagged otherwise. The default is to
	// keep.
	Unreadable
)

// String names c as a note says it.
func (c Class) String() string {
	switch c {
	case Sound:
		return "sound"
	case Absent:
		return "none"
	case Newer:
		return "a later release's"
	case Older:
		return "this release's own older form"
	case Damaged:
		return "damaged"
	}
	return "unreadable"
}

// ErrOlder is the error, wrapped (AsOlder), of a read of a record of this
// release's own older form (Class Older).
var ErrOlder = errors.New("this release's own older form of the record")

// ErrDamaged is the error, wrapped (AsDamaged), of a read of a damaged record
// (Class Damaged).
var ErrDamaged = errors.New("the record is damaged")

// AsOlder returns err, the error of a read of a record, tagged as this
// release's own older form: its text is err's, and errors.Is finds ErrOlder
// and each error err wraps in it. Nil is nil.
func AsOlder(err error) error { return tag(err, ErrOlder) }

// AsDamaged returns err, the error of a read of a record, tagged as damage:
// its text is err's, and errors.Is finds ErrDamaged and each error err
// wraps in it. Nil is nil.
func AsDamaged(err error) error { return tag(err, ErrDamaged) }

// tag returns err tagged with class, or nil for nil.
func tag(err, class error) error {
	if err == nil {
		return nil
	}
	return &taggedError{err: err, class: class}
}

// taggedError is an error of a read, tagged with its class's error.
type taggedError struct{ err, class error }

func (e *taggedError) Error() string { return e.err.Error() }

// Unwrap returns the error and its class's.
func (e *taggedError) Unwrap() []error { return []error{e.err, e.class} }

// ClassOf returns what err, the error of a read of a record, says the read
// found (rule A). The floor's verdict comes first: a later release's
// record is Newer, whatever else its read found; then none; then this
// release's older form and damage, each as the read tagged it; and any
// other error is Unreadable.
func ClassOf(err error) Class {
	switch {
	case err == nil:
		return Sound
	case errors.Is(err, floor.ErrNewer):
		return Newer
	case errors.Is(err, fs.ErrNotExist):
		return Absent
	case errors.Is(err, floor.ErrBelow), errors.Is(err, ErrOlder):
		return Older
	case errors.Is(err, ErrDamaged):
		return Damaged
	}
	return Unreadable
}

// MustKeep reports whether err, the error of a read of a record of local
// state, keeps the record from a write that isn't a sound replacement, and
// from every write over, or removal of, a record of KindState: true for
// every error but one that confirms no record is there (fs.ErrNotExist),
// false for none. A sound replacement of a record of KindCache writes over,
// or removes, one it keeps only when it is this release's own older form,
// or damaged (heals). One a release before v0.58.0 wrote (floor.ErrBelow)
// is Older by class, and kept all the same, of every kind: the format
// floor refuses it (#3166), and CS-13(b) has a pre-floor record refused,
// never written over or removed on that account. That is by design, not an
// oversight of rule C.
func MustKeep(err error) bool {
	c := ClassOf(err)
	return c != Sound && c != Absent
}

// ErrKept is the error, wrapped, of a write over or a removal of a record
// that a Record kept as it is.
var ErrKept = errors.New("a record of local state is kept as it is")

// Record is a record of local state: the file at Path, which What names,
// as "the resume state of upload 0123", that a write over or a removal of
// goes through. Name is its kind's name in the table of kinds (Kinds).
type Record struct {
	// Name is the record's in the table of kinds, which gives its kind.
	Name Name
	// What names the record in an error.
	What string
	// Path is its file.
	Path string
	// Read reads it with every check a read of it makes: nil for a sound
	// one, an error that wraps fs.ErrNotExist for none, and otherwise why
	// it can't be used, tagged by what it found (ClassOf).
	Read func() error
	// WayOn is the way on from the record kept for readErr, the error of
	// Read, or "" for the one readErr gives (floor.WayOn). nil is the one
	// readErr gives.
	WayOn func(readErr error) string
}

// Replace runs write, a write over r's record that isn't a sound
// replacement of it, when Read finds it sound or finds none. Otherwise it
// keeps the record as it is, writes nothing, and returns the error of that
// (Kept).
func (r Record) Replace(write func() error) error {
	if err := r.Read(); MustKeep(err) {
		return r.Kept("written over", err)
	}
	return write()
}

// ReplaceSound is Replace by write, a sound replacement of r's record, as
// a store's read of what a cache holds, or a fresh snapshot or scan (rule
// C). Of a record of KindCache it writes over one Read finds this
// release's own older form or Damaged too, and returns replaced, the note
// of that, which the caller says (the heartbeat, in a cycle); it keeps one
// Newer or Unreadable, and one a release before v0.58.0 wrote
// (floor.ErrBelow, heals). Of one of KindState it is Replace. write is atomic: a temp file, synced,
// renamed over the record, never a removal first.
func (r Record) ReplaceSound(write func() error) (replaced string, err error) {
	rerr := r.Read()
	heal := r.heals(rerr)
	if MustKeep(rerr) && !heal {
		return "", r.Kept("written over", rerr)
	}
	if err := write(); err != nil {
		return "", err
	}
	if heal {
		return r.noted("replaced", rerr), nil
	}
	return "", nil
}

// heals reports whether a sound replacement writes over, or removes, r's
// record, whose Read found err: one of KindCache that is this release's
// own older form, or Damaged. Not one a release before v0.58.0 wrote
// (floor.ErrBelow), which is Older by class: the format floor refuses it
// (#3166, CS-13(b)), and a pre-floor record is refused, never written over
// or removed on that account, so it is kept, of every kind.
func (r Record) heals(err error) bool {
	if r.Name.Kind() != KindCache || errors.Is(err, floor.ErrBelow) {
		return false
	}
	c := ClassOf(err)
	return c == Older || c == Damaged
}

// noted is the note of op, "replaced" or "removed", done to r's record,
// whose Read found err.
func (r Record) noted(op string, err error) string {
	return fmt.Sprintf("%s %s, %s, which was %s: %s", op, r.What, r.Path, ClassOf(err), floor.Fact(err))
}

// Remove removes r's file with rm, os.Remove when rm is nil, when Read
// finds it sound; none is no error. Otherwise it keeps the record as it
// is, removes nothing, and returns the error of that (Kept).
func (r Record) Remove(rm func(path string) error) error {
	err := r.Read()
	switch {
	case MustKeep(err):
		return r.Kept("removed", err)
	case err != nil:
		return nil // none
	}
	return r.remove(rm)
}

// RemoveSound is Remove of r's record once what holds it in its place is
// stored, as the full version a store confirmed stored in place of the
// versions a cycle found rewritten (rule C), or once the record it is kept
// for, its owner, is removed, as resume.DeleteStateNoting removes the
// parent snapshot beside the resume state it removes (#3170 review, round
// 4, finding 4; CheckSound), or is gone, as CleanupOrphanedParentSnapshots
// removes one no state is left for, DeleteParentSnapshotNoting one of a run
// that is over, and the manifest cache's Delete the records of a source no
// cycle runs for. Of a record of KindCache it removes one Read finds this
// release's own older form or Damaged too, and returns replaced, the note
// of that; it keeps one Newer or Unreadable, and one a release before
// v0.58.0 wrote (floor.ErrBelow, heals). Of one of KindState it is Remove.
// Remove, a plain removal, keeps a record of KindCache this release's own
// older form or Damaged: the guard lets it only where cacheKeeps says why
// (#3170 review, round 6, finding 5).
func (r Record) RemoveSound(rm func(path string) error) (replaced string, err error) {
	rerr := r.Read()
	switch {
	case r.heals(rerr):
		if err := r.remove(rm); err != nil {
			return "", err
		}
		return r.noted("removed", rerr), nil
	case MustKeep(rerr):
		return "", r.Kept("removed", rerr)
	case rerr != nil:
		return "", nil // none
	}
	return "", r.remove(rm)
}

// RemoveAsAsked is Remove of a record its user named to remove it, as the
// way on from a kept one does (`cargoship resume clean <id>`): it removes
// the record whatever its read finds, but one a later release wrote
// (floor.ErrNewer), which that release reads, and which it keeps.
func (r Record) RemoveAsAsked(rm func(path string) error) error {
	err := r.Read()
	switch {
	case errors.Is(err, floor.ErrNewer):
		return r.Kept("removed", err)
	case errors.Is(err, fs.ErrNotExist):
		return nil
	}
	return r.remove(rm)
}

// remove removes r's file with rm, os.Remove when rm is nil; none is no
// error.
func (r Record) remove(rm func(path string) error) error {
	if rm == nil {
		rm = os.Remove
	}
	if err := rm(r.Path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("remove %s, %s: %w", r.What, r.Path, err)
	}
	return nil
}

// Check returns the error of op kept from each of rs whose Read keeps it
// (MustKeep), joined (floor.Join), or nil when none does: the check of
// records that are one unit, which a removal keeps all of when it must
// keep one.
func Check(op string, rs ...Record) error {
	var kept []error
	for _, r := range rs {
		if err := r.Read(); MustKeep(err) {
			kept = append(kept, r.Kept(op, err))
		}
	}
	return floor.Join(kept...)
}

// CheckSound is Check of records that are one unit, removed soundly
// (RemoveSound): one of KindCache that RemoveSound removes, this release's
// own older form or a damaged one (heals), keeps none of them, as a sound
// removal removes it with the rest (#3170 review, round 4, finding 4). One
// of KindCache a later release wrote, one it can't read, and one a release
// before v0.58.0 wrote (floor.ErrBelow) keep them all, as Check's does.
func CheckSound(op string, rs ...Record) error {
	var kept []error
	for _, r := range rs {
		if err := r.Read(); MustKeep(err) && !r.heals(err) {
			kept = append(kept, r.Kept(op, err))
		}
	}
	return floor.Join(kept...)
}

// keptError is the error of a write or a removal kept from a record: its
// text, and the error of the read that kept it.
type keptError struct {
	text string
	err  error
}

func (e *keptError) Error() string { return e.text }

// Unwrap returns ErrKept and the error of the read.
func (e *keptError) Unwrap() []error { return []error{ErrKept, e.err} }

// Kept is the error of op, as "written over" or "removed", which err, the
// error of r's Read, kept from r's record: it names the record and its
// file, and says what the read found, with the way on, once (floor.WithWay):
// WayOn's, or else the one err gives.
func (r Record) Kept(op string, err error) error {
	way := floor.WayOn(err)
	if r.WayOn != nil {
		if w := r.WayOn(err); w != "" {
			way = w
		}
	}
	k := &keptError{text: fmt.Sprintf("kept %s, %s, as it is, not %s: %s", r.What, r.Path, op, floor.Fact(err)),
		err: err}
	if way == "" {
		return k
	}
	return floor.WithWay(k, way)
}
