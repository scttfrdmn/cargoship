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

// LastScan is how many files a writer's cycles of a source last found, the
// count the full version it uploads when its entry expires, or when the
// version it cached was deleted, is checked against (#1639 review). A full
// version leaves out every file of the dataset the scan doesn't find, and a
// dataset that doesn't record deletes holds every path it ever saw, so the
// writer's own recent count, not that dataset, is what tells a source that
// just lost files (an unmounted or half-mounted share) from one whose files
// came and went.
type LastScan struct {
	Key   Key       `json:"key"`
	Files int       `json:"files"`
	At    time.Time `json:"at"`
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
// link there is never followed), unreadable, corrupt, or for another key.
// Callers treat it as no record and say so; it is never a count of 0.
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
	var ls LastScan
	if err := json.Unmarshal(data, &ls); err != nil {
		return LastScan{}, false, fmt.Errorf("manifestcache: last scan %s is corrupt: %w", path, err)
	}
	if ls.Key != k || ls.Files < 0 || ls.At.IsZero() {
		return LastScan{}, false, fmt.Errorf("manifestcache: last scan %s doesn't record this source's count", path)
	}
	return ls, true, nil
}

// SaveLastScan records that a cycle of k's source found files files at at.
// It writes a new file, 0600 and created exclusively, then renames it into
// place, so a crash leaves the record before it, and a link at the record's
// name is replaced, never written through: the agent runs as root.
func (s *Store) SaveLastScan(k Key, files int, at time.Time) error {
	data, err := json.Marshal(LastScan{Key: k, Files: files, At: at.UTC()})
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
	if err := os.Rename(name, s.LastScanPath(k)); err != nil {
		_ = os.Remove(name)
		return fmt.Errorf("manifestcache: install last scan: %w", err)
	}
	return nil
}
