package manifestcache

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// LastScan is a writer's record of how many files its cycles of a source
// found (#1639 review). The full version it uploads when its entry expires,
// or when the version it cached was deleted, is checked against Anchor. A
// full version leaves out every file of the dataset the scan doesn't find,
// and a dataset that doesn't record deletes holds every path it ever saw, so
// the writer's own recent count, not that dataset, is what tells a source
// that just lost files (an unmounted or half-mounted share) from one whose
// files came and went.
//
// The record is anchored. A full version sets Anchor to the count it found,
// and a cycle that finds more raises it, but no other cycle lowers it. A
// cycle within the cap of Anchor records its count as Files; one further
// below it records nothing. So a share that loses its files in steps, each
// within the cap of the one before, can't walk the count down to what the
// full version at expiry then finds.
type LastScan struct {
	Key Key `json:"key"`
	// Files is how many files the last cycle that moved the record found,
	// at At.
	Files int       `json:"files"`
	At    time.Time `json:"at"`
	// Anchor is how many files the writer's last full version found, or the
	// most any cycle found since, at AnchorAt. It is never below Files.
	Anchor   int       `json:"anchor"`
	AnchorAt time.Time `json:"anchor_at"`
}

// lastScanFile is LastScan as stored. A count is a pointer, so a record
// without it reads as no count rather than as a count of 0.
type lastScanFile struct {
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
// finds.
func (s *Store) LastScanPath(k Key) string {
	return filepath.Join(s.dir, strings.TrimSuffix(k.filename(), ".json")+lastScanSuffix)
}

// LoadLastScan returns k's LastScan, and false when none is recorded. An
// error is a record that is there but can't be used: not a regular file (a
// link there is never followed), unreadable, corrupt, without a count or an
// anchor, or for another key. Callers treat it as no record and say so; it
// is never a count of 0.
func (s *Store) LoadLastScan(k Key) (LastScan, bool, error) {
	path := s.LastScanPath(k)
	fi, err := os.Lstat(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return LastScan{}, false, nil
	case err != nil:
		return LastScan{}, false, fmt.Errorf("manifestcache: last scan %s: %w", path, err)
	case !fi.Mode().IsRegular():
		return LastScan{}, false, fmt.Errorf("manifestcache: last scan %s is not a regular file (%v), so it isn't read", path, fi.Mode().Type())
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return LastScan{}, false, fmt.Errorf("manifestcache: read last scan %s: %w", path, err)
	}
	var f lastScanFile
	if err := json.Unmarshal(data, &f); err != nil {
		return LastScan{}, false, fmt.Errorf("manifestcache: last scan %s is corrupt: %w", path, err)
	}
	switch {
	case f.Key != k:
		return LastScan{}, false, fmt.Errorf("manifestcache: last scan %s doesn't record this source's count", path)
	case f.Files == nil || f.Anchor == nil:
		return LastScan{}, false, fmt.Errorf("manifestcache: last scan %s has no files or no anchor field, so it records no count", path)
	case *f.Files < 0 || *f.Anchor < *f.Files || f.At.IsZero() || f.AnchorAt.IsZero():
		return LastScan{}, false, fmt.Errorf("manifestcache: last scan %s doesn't record a valid count", path)
	}
	return LastScan{Key: f.Key, Files: *f.Files, At: f.At, Anchor: *f.Anchor, AnchorAt: f.AnchorAt}, true, nil
}

// SaveLastScan records ls as its key's LastScan. It writes a new file, 0600
// and created exclusively, then renames it into place, so a crash leaves the
// record before it, and a link at the record's name is replaced, never
// written through: the agent runs as root.
func (s *Store) SaveLastScan(ls LastScan) error {
	data, err := json.Marshal(lastScanFile{Key: ls.Key, Files: &ls.Files, At: ls.At.UTC(), Anchor: &ls.Anchor, AnchorAt: ls.AnchorAt.UTC()})
	if err != nil {
		return fmt.Errorf("manifestcache: marshal last scan: %w", err)
	}
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return fmt.Errorf("manifestcache: create cache dir: %w", err)
	}
	tmp, err := os.CreateTemp(s.dir, ".lastscan-*.tmp")
	if err != nil {
		return fmt.Errorf("manifestcache: create last scan: %w", err)
	}
	name := tmp.Name()
	_, werr := tmp.Write(data)
	if cerr := tmp.Close(); werr == nil {
		werr = cerr
	}
	if werr != nil {
		_ = os.Remove(name)
		return fmt.Errorf("manifestcache: write last scan: %w", werr)
	}
	if err := os.Rename(name, s.LastScanPath(ls.Key)); err != nil {
		_ = os.Remove(name)
		return fmt.Errorf("manifestcache: install last scan: %w", err)
	}
	return nil
}
