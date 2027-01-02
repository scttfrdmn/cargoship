package cmd

import (
	"errors"
	"fmt"
	"io"

	"github.com/scttfrdmn/cargoship/internal/floor"
	"github.com/scttfrdmn/cargoship/internal/termsafe"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// cleanLocks are the locks of runs a `resume clean` takes of the uploads
// whose states it removes (#3159), by upload ID. A run that crashed leaves
// the lock file of its upload's runs, ~/.cargoship/state/<id>.lock, which
// no process holds, and a clean that removed the state left it until the
// upload ran again. Removing it unlocked would break the exclusion the lock
// is for (#3137): a run that holds it keeps holding a lock on a file with
// no path, and a second run makes a new one and takes that. So the clean
// takes each upload's lock, as a run takes it, without making the state
// directory, before it removes the state; releasing it removes the lock
// file. One a run under this state directory holds keeps the state and the
// lock file, and so does one it can't take, which can't tell whether a run
// holds it.
// No run of an upload starts while the clean holds its lock.
//
// #3170 review, round 6: the lock file goes only with a state confirmed
// gone: one the clean removed (removed, once the removal returned), and,
// round 7, one the read under the lock finds isn't there, of which the
// clean's take made the file. Every other lock it took is unlocked with
// its file kept (unlockAll, and fresh for a state it skips). Rounds 4 and
// 5 released by default and kept by case (a later release's state, one
// the removal kept, a failed mark, a held reservation), so a case not
// listed, a state the read under the lock found below the floor,
// incomplete, damaged or unreadable, or one that no longer qualified, lost
// its lock file.
type cleanLocks struct {
	lock    cleanLocker
	held    map[string]*resume.UploadLock
	failed  int     // the locks it couldn't take, other than ones a run holds
	refused []error // the states the format floor refused on the read again (fresh)
}

// cleanLocker takes the lock of upload id's runs for a clean of its state:
// cleanLock, or in a test one that a run's write of the state comes just
// before (#3159 review, round 2).
type cleanLocker func(id string) (l *resume.UploadLock, held bool, err error)

// take takes the lock of upload id's runs (c.lock), and reports whether
// the clean may remove its state. One a run holds, or one it can't take,
// it says on warn that it keeps, and why.
func (c *cleanLocks) take(warn io.Writer, id string) bool {
	l, held, err := c.lock(id)
	if err != nil {
		_, _ = fmt.Fprintf(warn, "⚠️  Kept the resume state of upload %s: %s\n", termsafe.Line(id), termsafe.Line(err.Error()))
		if !held {
			c.failed++
		}
		return false
	}
	if c.held == nil {
		c.held = map[string]*resume.UploadLock{}
	}
	if l != nil {
		c.held[id] = l
	}
	return true
}

// fresh takes the lock of upload id's runs (take), reads its state again
// holding it, and returns that read where qualifies, the clean's test of a
// state it removes, holds of it. The clean decides from that read alone
// (#3159 review, round 2): its listing chose the state from a read made
// before the take, and a run that completed the upload, or stored its
// state again, in between was judged on what it no longer was. A state
// gone by then, or one that no longer qualifies, it skips silently,
// releasing the lock; one it can't read again it keeps, and says so on
// warn, as the listing skips one it can't read. #3166 review round 3: but
// one the format floor refuses it keeps, and refusals names, as the
// listing's refusal of one names it, so the clean fails: it said so on warn
// alone, and the clean could exit 0. #3170 review, round 6: each it skips
// it unlocks, with its lock file kept (unlock), whatever the read found.
// Round 7: but one the read under the lock confirms gone it releases, with
// its lock file (removed), which its take made: nothing else removed it.
func (c *cleanLocks) fresh(warn io.Writer, id string, qualifies func(*resume.UploadState) bool) *resume.UploadState {
	if !c.take(warn, id) {
		return nil
	}
	s, err := resume.LoadState(id)
	switch {
	case err == nil && qualifies(s):
		return s
	case errors.Is(err, resume.ErrStateNotFound):
		c.removed(id) // #3170 review, round 7: confirmed gone, under the lock
		return nil
	case floor.Refused(err):
		c.refused = append(c.refused, resume.FloorRefusal(id, err))
	case err != nil:
		_, _ = fmt.Fprintf(warn, "⚠️  Kept the resume state of upload %s: it can't be read again under the lock of its "+
			"runs: %s\n", termsafe.Line(id), termsafe.Line(err.Error()))
	}
	c.unlock(id)
	return nil
}

// unlock unlocks the lock of upload id's runs that c holds, and keeps its
// lock file.
func (c *cleanLocks) unlock(id string) {
	if l, ok := c.held[id]; ok {
		_ = l.Unlock()
		delete(c.held, id)
	}
}

// removed releases the lock of upload id's runs that c holds, which removes
// its lock file, for a state confirmed gone: the clean removed it, and the
// removal returned (#3170 review, round 6), or the read under the lock
// found none (round 7). It is the one place a clean of states lets a lock
// file go.
func (c *cleanLocks) removed(id string) {
	if l, ok := c.held[id]; ok {
		_ = l.Release()
		delete(c.held, id)
	}
}

// unlockAll unlocks each lock c still holds, and keeps its lock file: the
// lock of each state the clean didn't remove, whatever kept it. A clean
// defers it.
func (c *cleanLocks) unlockAll() {
	for id := range c.held {
		c.unlock(id)
	}
}

// refusals is the refusal of the states the format floor refused on the
// read again (fresh), each named with its file and the way on from it, or
// nil for none (#3166 review round 3).
func (c *cleanLocks) refusals() error { return floor.Join(c.refused...) }

// err is the error of the locks it couldn't take: one that matches
// resume.ErrNotRemoved, as for a state it couldn't remove (#2319), or nil.
func (c *cleanLocks) err() error { return resume.NotRemovedError(c.failed) }

// cleanLock takes the lock of upload id's runs for a clean of its state
// (cleanLocks), as a run takes it, but makes no state directory
// (resume.LockUploadExisting). It is nil, with no error, where there is no
// lock to take: no state directory, or an ID that can't name a state file,
// of which no run takes a lock. A run that holds it is an error, with held
// set; so is a lock it can't take, which can't tell whether a run holds it.
func cleanLock(id string) (l *resume.UploadLock, held bool, err error) {
	l, err = resume.LockUploadExisting(id)
	var locked *resume.UploadLockedError
	var noDir *resume.NoStateDirError
	switch {
	case err == nil:
		return l, false, nil
	case errors.As(err, &noDir), errors.Is(err, resume.ErrInvalidUploadID):
		return nil, false, nil
	case errors.As(err, &locked):
		return nil, true, fmt.Errorf("a run of it %s is going, as %s holds the lock of its runs, %s, "+
			"which keeps a second run of it out (#3137): its state and lock file are kept, as removing the lock file "+
			"would let a second run in. Let that run finish, or stop it, and run this again. %s", locked.StateDir(),
			locked.Holder(), locked.Path, locked.StaleLock())
	}
	return nil, false, fmt.Errorf("the lock of its runs %s can't be taken, so whether a run of it is "+
		"going can't be told: %w", resume.UnderThisStateDir(), err)
}
