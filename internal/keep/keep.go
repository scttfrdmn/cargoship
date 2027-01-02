// Package keep is the one rule of what a write over, or a removal of, a
// record of local state keeps (#3170 review, round 3): a local resume state
// and the parent snapshot beside it (pkg/resume), a restore job
// (pkg/restore), and a manifest cache's records, its entries, pending
// versions, last scans and versions found rewritten (pkg/manifestcache).
//
// Each write over one, and each removal of one, goes through a Record. It
// reads the record first, with every check a read of it makes, and keeps
// it as it is unless that read finds it sound or confirms there is none
// (MustKeep). A read refuses one a later release wrote, one a release
// before v0.58.0 wrote, one that lacks what every record of its kind this
// release writes records, one that isn't its kind's JSON, and one the file
// system won't give up: each may be what some reader needs, a later
// release or the user, and nothing that writes over it can tell which.
// Each site decided that for itself, and each decided differently: a
// resume wrote over a state that had become incomplete since it read it,
// and a ghostship agent's retire of a failed cycle removed a state it
// couldn't read at all.
//
// The guard, guard_test.go, fails on a write over or a removal of such a
// record anywhere but through a Record, and names each exception it
// allows with its reason.
package keep

import (
	"errors"
	"fmt"
	"io/fs"
	"os"

	"github.com/scttfrdmn/cargoship/internal/floor"
)

// MustKeep reports whether err, the error of a read of a record of local
// state, keeps the record as it is: true for every error but one that
// confirms no record is there (fs.ErrNotExist), false for none. A record
// the format floor refuses (floor.Refused), one that lacks a key every
// record of its kind records, one that doesn't decode, and one a
// permission or an I/O error keeps unread are all kept: the default is to
// keep.
//
// One exception, and only one, is named here and in the guard's list,
// with its reason: "a cache of store data: this release's own older form
// is re-read from the store, #3170". A manifest cache entry that decodes,
// and is this release's own older form, one a release before v0.58.0
// wrote (floor.ErrBelow), one that lacks a key every entry records, or one
// of an older schema_version, is written over by the entry a successful
// read of the store makes (Record.ReplaceFromStore). Every other record a read refuses is kept:
// one a later release wrote, one that doesn't decode, as a later release's
// format may not, and one a permission or an I/O error keeps unread.
func MustKeep(err error) bool {
	return err != nil && !errors.Is(err, fs.ErrNotExist)
}

// ErrKept is the error, wrapped, of a write over or a removal of a record
// that a Record kept as it is (MustKeep).
var ErrKept = errors.New("a record of local state is kept as it is")

// Record is a record of local state: the file at Path, which What names,
// as "the resume state of upload 0123", that a write over or a removal of
// goes through.
type Record struct {
	// What names the record in an error.
	What string
	// Path is its file.
	Path string
	// Read reads it with every check a read of it makes: nil for a sound
	// one, an error that wraps fs.ErrNotExist for none, and otherwise why
	// it can't be used.
	Read func() error
	// WayOn is the way on from the record kept for readErr, the error of
	// Read, or "" for the one readErr gives (floor.WayOn). nil is the one
	// readErr gives.
	WayOn func(readErr error) string
}

// Replace runs write, a write over r's record, when Read finds it sound or
// finds none. Otherwise it keeps the record as it is, writes nothing, and
// returns the error of that (Kept).
func (r Record) Replace(write func() error) error {
	if err := r.Read(); MustKeep(err) {
		return r.Kept("written over", err)
	}
	return write()
}

// ReplaceFromStore is Replace of an entry of a cache of store data, the
// manifest cache's, by write, the entry a successful read of the store
// made: the one exception to MustKeep (see there). It writes over, too, an
// entry whose Read error is one of older, the errors of this release's own
// older form, and keeps every other. The caller checks that the entry
// decodes before it gives one of older.
func (r Record) ReplaceFromStore(write func() error, older ...error) error {
	if err := r.Read(); MustKeep(err) && !isAny(err, older) {
		return r.Kept("written over", err)
	}
	return write()
}

// isAny reports whether err is one of targets.
func isAny(err error, targets []error) bool {
	for _, t := range targets {
		if errors.Is(err, t) {
			return true
		}
	}
	return false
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
