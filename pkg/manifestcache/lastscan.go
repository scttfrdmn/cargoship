package manifestcache

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/scttfrdmn/cargoship/internal/floor"
	"github.com/scttfrdmn/cargoship/internal/keep"
)

// LastScan is a writer's record of how many files its cycles of a source
// found (#1639 review). The full version it uploads when its expired entry
// can't be re-validated (#1757), or when the version it cached was deleted,
// is checked against Anchor. A
// full version leaves out every file of the dataset the scan doesn't find,
// and a dataset that doesn't record deletes holds every path it ever saw, so
// the writer's own recent count, not that dataset, is what tells a source
// that just lost files (an unmounted or half-mounted share) from one whose
// files came and went.
//
// The record is anchored. A full version sets Anchor to the count it found,
// a cycle that finds more raises it, and the deletions a version records
// lower it; nothing else does. A cycle within the cap of Anchor records its
// count as Files; one further below it records nothing. So a share that
// loses its files in steps, each within the cap of the one before, can't
// walk the count down to what the full version at expiry then finds.
type LastScan struct {
	Key Key `json:"key"`
	// Files is how many files the last cycle that moved the record found,
	// at At.
	Files int       `json:"files"`
	At    time.Time `json:"at"`
	// Anchor is how many files the writer's last full version found, or the
	// most any cycle found since, less the deletions recorded since, at
	// AnchorAt. It is never below Files.
	Anchor   int       `json:"anchor"`
	AnchorAt time.Time `json:"anchor_at"`
}

// lastScanFile is LastScan as stored. A count is a pointer, so a record
// without it reads as no count rather than as a count of 0.
type lastScanFile struct {
	Floor    string    `json:"format_floor"` // floor.Mark (#3166)
	Key      Key       `json:"key"`
	Files    *int      `json:"files"`
	At       time.Time `json:"at"`
	Anchor   *int      `json:"anchor"`
	AnchorAt time.Time `json:"anchor_at"`
}

// lastScanSuffix names a LastScan file. It isn't ".json", so a LastScan is
// never taken for an entry.
const lastScanSuffix = ".lastscan"

// LastScanPath is the file the store keeps k's LastScan in. Deleting it is
// the way past a refusal for a source whose files really are gone: the next
// full version is checked only for an empty source, and records the count it
// finds. That holds while the record's lock is marked (LastScanWritten).
func (s *Store) LastScanPath(k Key) string {
	return filepath.Join(s.dir, strings.TrimSuffix(k.filename(), ".json")+lastScanSuffix)
}

// lastScanLockSuffix names the file a LastScan's writes lock (lockRecord).
// It stays behind: removing it while a cycle holds it would let the next
// cycle lock a new file beside it. It is also the mark that a record was
// written for its key here (LastScanWritten, #1928 review round 2), so
// nothing but Delete, for a source no cycle runs for, removes it, and Delete
// removes it last.
const lastScanLockSuffix = ".lastscan.lock"

// lastScanWrittenMark is what UpdateLastScan writes into a record's lock file
// once the record is saved (LastScanWritten).
const lastScanWrittenMark = "1\n"

// LastScanWritten reports whether a LastScan was ever written for k in this
// store (#1928 review round 2). UpdateLastScan, which every cycle's write
// goes through, writes a mark into the record's lock file once the record is
// saved, and the lock stays, so a record that is missing beside a marked
// lock was removed, as the reset a refusal names removes it. A record
// missing with no marked lock beside it was never written here: as on the
// first cycle after an upgrade from a release before v0.52.0, after the
// cache volume was recreated, or for a watch path whose spelling, and so its
// key, changed (#1717). #1928 review round 3: the lock alone, which
// UpdateLastScan creates before it saves, marked the record written, so a
// crash or a full disk between the two read as a reset. A lock that is empty,
// not a regular file, or can't be checked counts as none, so the full
// version is checked against the dataset, failing closed.
func (s *Store) LastScanWritten(k Key) bool {
	fi, err := os.Lstat(s.lastScanLockPath(k))
	return err == nil && fi.Mode().IsRegular() && fi.Size() > 0
}

// markLastScanWritten writes the mark LastScanWritten checks into path, k's
// lock, which lock holds: nil on a platform with no lock (lockRecord), where
// the file is written by its name.
func markLastScanWritten(lock *os.File, path string) error {
	if lock == nil {
		return os.WriteFile(path, []byte(lastScanWrittenMark), 0o600)
	}
	if fi, err := lock.Stat(); err == nil && fi.Size() > 0 {
		return nil
	}
	_, err := lock.WriteAt([]byte(lastScanWrittenMark), 0)
	return err
}

// unmarkLastScan empties k's lock, under the lock, so k reads as never
// written (#1928 review round 3): Delete does it first, so a Delete that
// stops part way, between the record and the lock, doesn't leave a marked
// lock with no record beside it, which reads as a reset. A lock that isn't a
// marked regular file is left as it is.
func (s *Store) unmarkLastScan(k Key) error {
	path := s.lastScanLockPath(k)
	if fi, err := os.Lstat(path); err != nil || !fi.Mode().IsRegular() || fi.Size() == 0 {
		return nil
	}
	lock, err := lockRecord(path)
	if err != nil {
		return fmt.Errorf("manifestcache: lock last scan: %w", err)
	}
	if lock == nil {
		err = os.Truncate(path, 0)
	} else {
		err = lock.Truncate(0)
	}
	if uerr := unlockRecord(lock); err == nil {
		err = uerr
	}
	if err != nil {
		return fmt.Errorf("manifestcache: unmark last scan: %w", err)
	}
	return nil
}

// maxLastScanBytes bounds what a record's read takes in. A record is a few
// hundred bytes.
const maxLastScanBytes = 64 << 10

func (s *Store) lastScanLockPath(k Key) string {
	return filepath.Join(s.dir, strings.TrimSuffix(k.filename(), ".json")+lastScanLockSuffix)
}

// LoadLastScan returns k's LastScan, and false when none is recorded. An
// error is a record that is there but can't be used: not a regular file (a
// link there is never followed), unreadable, corrupt, without a count or an
// anchor, or for another key. Callers treat it as no record and say so; it
// is never a count of 0. The record is opened without following a link and
// then checked through the open file (#1639 round 4), so it can't be swapped
// for a link between a check of its path and its read.
func (s *Store) LoadLastScan(k Key) (LastScan, bool, error) {
	path := s.LastScanPath(k)
	r, err := openRecord(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return LastScan{}, false, nil
	case err != nil:
		return LastScan{}, false, fmt.Errorf("manifestcache: last scan %s isn't read (a link there isn't followed): %w", path, err)
	}
	defer func() { _ = r.Close() }() // read-only: a close error loses nothing
	fi, err := r.Stat()
	switch {
	case err != nil:
		return LastScan{}, false, fmt.Errorf("manifestcache: last scan %s: %w", path, err)
	case !fi.Mode().IsRegular():
		return LastScan{}, false, fmt.Errorf("manifestcache: last scan %s is not a regular file (%v), so it isn't read", path, fi.Mode().Type())
	}
	data, err := io.ReadAll(io.LimitReader(r, maxLastScanBytes))
	if err != nil {
		return LastScan{}, false, fmt.Errorf("manifestcache: read last scan %s: %w", path, err)
	}
	if err := floor.CheckJSON("manifestcache: last scan "+path, data); err != nil { // #3166
		return LastScan{}, false, err
	}
	// #3170 review, round 4, rule A: the floor's check above comes first;
	// what it lets through is this release's, and a body that doesn't
	// decode, or check, is damage (keep.AsDamaged).
	var f lastScanFile
	if err := json.Unmarshal(data, &f); err != nil {
		return LastScan{}, false, keep.AsDamaged(fmt.Errorf("manifestcache: last scan %s is corrupt: %w", path, err))
	}
	if err := refuseIncomplete("last scan "+path, data, &f); err != nil { // #3170
		return LastScan{}, false, err
	}
	switch {
	case f.Key != k:
		return LastScan{}, false, keep.AsDamaged(fmt.Errorf("manifestcache: last scan %s doesn't record this source's count", path))
	case f.Files == nil || f.Anchor == nil:
		return LastScan{}, false, keep.AsDamaged(fmt.Errorf("manifestcache: last scan %s has no files or no anchor field, so it records no count", path))
	case *f.Files < 0 || *f.Anchor < *f.Files || f.At.IsZero() || f.AnchorAt.IsZero():
		return LastScan{}, false, keep.AsDamaged(fmt.Errorf("manifestcache: last scan %s doesn't record a valid count", path))
	}
	return LastScan{Key: f.Key, Files: *f.Files, At: f.At, Anchor: *f.Anchor, AnchorAt: f.AnchorAt}, true, nil
}

// UpdateLastScan replaces k's LastScan with what update makes of it, under
// an exclusive lock on k's record, so two cycles that share the cache
// directory, as two agents for one writer would, can't write over each
// other's change (#1639 round 4). update gets the record on disk, and false
// when there is none or it can't be used (the cycle reported that when it
// loaded it), and returns the record to write and whether to write it. Once
// the record is saved, it marks the lock file, which marks that a record was
// written (LastScanWritten); the lock alone doesn't. A record the format
// floor refuses (#3166) is the error, and update isn't called: #3166 review
// round 2, it was taken for none, and written over. #3170 review, round 3:
// nor is any other a read refuses written over: update gets it as none, and
// a write of what it returns keeps the record, and is the error.
func (s *Store) UpdateLastScan(k Key, update func(cur LastScan, ok bool) (LastScan, bool)) (err error) {
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return fmt.Errorf("manifestcache: create cache dir: %w", err)
	}
	lock, err := lockRecord(s.lastScanLockPath(k))
	if err != nil {
		return fmt.Errorf("manifestcache: lock last scan: %w", err)
	}
	defer func() {
		if uerr := unlockRecord(lock); uerr != nil && err == nil {
			err = fmt.Errorf("manifestcache: unlock last scan: %w", uerr)
		}
	}()
	cur, ok, lerr := s.LoadLastScan(k)
	switch {
	case floor.Refused(lerr):
		return lerr
	case lerr != nil:
		cur, ok = LastScan{}, false
	}
	next, write := update(cur, ok)
	if !write {
		return nil
	}
	next.Key = k
	if err := s.SaveLastScan(next); err != nil {
		return err
	}
	if err := markLastScanWritten(lock, s.lastScanLockPath(k)); err != nil {
		return fmt.Errorf("%w: %w", ErrLastScanNotMarked, err)
	}
	return nil
}

// ErrLastScanNotMarked is returned, wrapped, by UpdateLastScan when it saved
// the record but couldn't write the mark into its lock (LastScanWritten,
// #1928 review round 4). The record is used as saved. A removal of it then
// reads as a record never written here, not as a reset, so the next full
// version is checked against the dataset.
var ErrLastScanNotMarked = errors.New("manifestcache: the last scan is saved, but not marked written")

// SaveLastScan records ls as its key's LastScan. It writes a new file, 0600
// and created exclusively, then renames it into place, so a crash leaves the
// record before it, and a link at the record's name is replaced, never
// written through: the agent runs as root.
func (s *Store) SaveLastScan(ls LastScan) error {
	data, err := json.Marshal(lastScanFile{Floor: floor.Mark, Key: ls.Key, Files: &ls.Files, At: ls.At.UTC(), Anchor: &ls.Anchor, AnchorAt: ls.AnchorAt.UTC()})
	if err != nil {
		return fmt.Errorf("manifestcache: marshal last scan: %w", err)
	}
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return fmt.Errorf("manifestcache: create cache dir: %w", err)
	}
	// #3170 review, round 3: never over one a read refuses (keep.MustKeep),
	// as UpdateLastScan wrote over one that couldn't be used. Round 4, rule
	// C: a last scan is a cache's record (keep.KindCache), and the one
	// saved is a fresh scan's count, or one a sound record's read made,
	// UpdateLastScan's, a sound replacement, so it writes over this
	// release's own older form of the record, and a damaged one, too, and
	// notes that for TakeReplaced; it keeps one a later release wrote, and
	// one it can't read.
	note, err := s.lastScanRecord(ls.Key).ReplaceSound(func() error {
		return s.installLastScan(s.LastScanPath(ls.Key), data)
	})
	s.noteReplaced(ls.Key, note)
	return err
}

// lastScanRecord is the keep.Record of k's LastScan (#3170 review, round
// 3), read as LoadLastScan reads it.
func (s *Store) lastScanRecord(k Key) keep.Record {
	return keep.Record{Name: keep.LastScan, What: "the manifest cache's last scan", Path: s.LastScanPath(k),
		Read: func() error {
			_, _, err := s.LoadLastScan(k)
			return err
		}, WayOn: cacheWayOn("remove it, and the next cycle records the count it finds")}
}

// installLastScan writes data, a LastScan's encoding, as the record at
// path, through a temp file created exclusively and a rename, synced.
// SaveLastScan calls it through the record's keep.Record.
func (s *Store) installLastScan(path string, data []byte) error {
	tmp, err := os.CreateTemp(s.dir, ".lastscan-*.tmp")
	if err != nil {
		return fmt.Errorf("manifestcache: create last scan: %w", err)
	}
	name := tmp.Name()
	_, werr := tmp.Write(data)
	if serr := s.fsync.SyncFile(tmp); werr == nil { // #2959, as Save does
		werr = serr
	}
	if cerr := tmp.Close(); werr == nil {
		werr = cerr
	}
	if werr != nil {
		_ = os.Remove(name)
		return fmt.Errorf("manifestcache: write last scan: %w", werr)
	}
	if err := os.Rename(name, path); err != nil {
		_ = os.Remove(name)
		return fmt.Errorf("manifestcache: install last scan: %w", err)
	}
	_ = s.fsync.SyncDir(s.dir) // best-effort once the record is in place (#2960 review round 2)
	return nil
}
