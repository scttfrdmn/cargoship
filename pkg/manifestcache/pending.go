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

	"github.com/scttfrdmn/cargoship/internal/floor"
	"github.com/scttfrdmn/cargoship/internal/keep"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// Pending is a version a writer's cycle wrote the manifest of without being
// able to tell whether S3 stored it (#1952). The response to every attempt of
// the write was lost, and the writer's role can't read its manifests, so the
// read-back that settles such a write was denied. The cycle left the entry on
// the version before, and the next one built on that again, which stored a
// second version of the same change. The cycle records the version instead,
// and the next one lists its key: the writer may list its own prefix.
type Pending struct {
	// Base is the upload ID of the entry the cycle found, as LoadExpired
	// reads it, or "" when it found none. A pending version is settled only
	// against that entry: once another is saved, it is stale.
	Base string `json:"base,omitempty"`
	// Sent is the manifest object the write sent, as a listing would report
	// it (manifest.SentObject.Expected).
	Sent manifest.ObjectStamp `json:"sent"`
	// KMS is set when the write was under a KMS key, which gives the object
	// an ETag that isn't the MD5 of its bytes.
	KMS bool `json:"kms,omitempty"`
}

// Stored reports whether listed, the object a listing found at p.Sent's key,
// is the one the write sent: its size, and its ETag unless the write was
// under a KMS key.
func (p Pending) Stored(listed manifest.ObjectStamp) bool {
	if listed.Key != p.Sent.Key || listed.Size != p.Sent.Size {
		return false
	}
	return p.KMS || strings.Trim(listed.ETag, `"`) == strings.Trim(p.Sent.ETag, `"`)
}

// pendingFile is a source's Pending as stored, with the version's manifest.
type pendingFile struct {
	Floor          string          `json:"format_floor"` // floor.Mark (#3166)
	Key            Key             `json:"key"`
	Pending        Pending         `json:"pending"`
	ManifestSHA256 string          `json:"manifest_sha256"`
	Manifest       json.RawMessage `json:"manifest"`
}

// pendingSuffix names a source's Pending file. It isn't ".json", so it is
// never taken for an entry.
const pendingSuffix = ".pending"

// PendingPath is the file the store keeps k's Pending in.
func (s *Store) PendingPath(k Key) string {
	return filepath.Join(s.dir, strings.TrimSuffix(k.filename(), ".json")+pendingSuffix)
}

// SavePending records p, with m, the manifest of the version whose write
// p.Sent is, as k's pending version. It writes a new file, 0600, then renames
// it into place, as Save does: the manifest names every file of the version.
func (s *Store) SavePending(k Key, p Pending, m *manifest.Manifest) error {
	if m == nil || p.Sent.Key == "" {
		return errors.New("manifestcache: save pending: no manifest, or no key it was sent to")
	}
	raw, err := m.ToCompactJSON() // #3166: with the format floor
	if err != nil {
		return fmt.Errorf("manifestcache: marshal pending manifest: %w", err)
	}
	data, err := json.Marshal(pendingFile{Floor: floor.Mark, Key: k, Pending: p, ManifestSHA256: sha256Hex(raw), Manifest: raw})
	if err != nil {
		return fmt.Errorf("manifestcache: marshal pending: %w", err)
	}
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return fmt.Errorf("manifestcache: create cache dir: %w", err)
	}
	path := s.PendingPath(k)
	// #3170 review, round 3: never over one a read refuses (keep.MustKeep).
	return s.pendingRecord(k).Replace(func() error { return s.installPending(path, data) })
}

// pendingRecord is the keep.Record of k's pending version (#3170 review,
// round 3), read as LoadPending reads it.
func (s *Store) pendingRecord(k Key) keep.Record {
	return keep.Record{Name: keep.PendingVersion, What: "the manifest cache's pending version", Path: s.PendingPath(k),
		Read: func() error {
			_, _, _, err := s.LoadPending(k)
			return err
		}, WayOn: cacheWayOn("remove it: until then, a version a cycle couldn't confirm it stored isn't looked " +
			"for, and if one is stored, the next version with its changes is a second one")}
}

// installPending writes data, a pending version's encoding, as the record
// at path, through a temp file and a rename, synced. SavePending calls it
// through the record's keep.Record.
func (s *Store) installPending(path string, data []byte) error {
	tmp, err := os.CreateTemp(s.dir, ".pending-*.tmp")
	if err != nil {
		return fmt.Errorf("manifestcache: create pending: %w", err)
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
		return fmt.Errorf("manifestcache: write pending: %w", werr)
	}
	if err := os.Rename(name, path); err != nil {
		_ = os.Remove(name)
		return fmt.Errorf("manifestcache: install pending %s: %w", path, err)
	}
	_ = s.fsync.SyncDir(s.dir) // best-effort once the record is in place (#2960 review round 2)
	return nil
}

// LoadPending returns k's pending version and its manifest, with ok false
// when none is recorded. An error is a record that is there but can't be
// used: not a regular file (a link there isn't followed), unreadable,
// corrupt, for another key, without the key it was sent to, or with a
// manifest that doesn't match its digest or can't be read. It is opened as
// LoadRewrites opens its record.
func (s *Store) LoadPending(k Key) (p Pending, m *manifest.Manifest, ok bool, err error) {
	path := s.PendingPath(k)
	r, err := openRecord(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return Pending{}, nil, false, nil
	case err != nil:
		return Pending{}, nil, false, fmt.Errorf("manifestcache: pending %s isn't read (a link there isn't followed): %w",
			path, err)
	}
	defer func() { _ = r.Close() }() // read-only: a close error loses nothing
	fi, err := r.Stat()
	switch {
	case err != nil:
		return Pending{}, nil, false, fmt.Errorf("manifestcache: pending %s: %w", path, err)
	case !fi.Mode().IsRegular():
		return Pending{}, nil, false, fmt.Errorf("manifestcache: pending %s is not a regular file (%v), so it isn't read",
			path, fi.Mode().Type())
	}
	data, err := io.ReadAll(r)
	if err != nil {
		return Pending{}, nil, false, fmt.Errorf("manifestcache: read pending %s: %w", path, err)
	}
	if err := floor.CheckJSON("manifestcache: pending "+path, data); err != nil { // #3166
		return Pending{}, nil, false, err
	}
	var f pendingFile
	switch err := json.Unmarshal(data, &f); {
	case err != nil:
		return Pending{}, nil, false, fmt.Errorf("manifestcache: pending %s is corrupt: %w", path, err)
	}
	if err := refuseIncomplete("pending "+path, data, &f); err != nil { // #3170
		return Pending{}, nil, false, err
	}
	switch {
	case f.Key != k:
		return Pending{}, nil, false, fmt.Errorf("manifestcache: pending %s doesn't record this source's version", path)
	case f.Pending.Sent.Key == "":
		return Pending{}, nil, false, fmt.Errorf("manifestcache: pending %s records no key", path)
	case sha256Hex(f.Manifest) != f.ManifestSHA256:
		return Pending{}, nil, false, fmt.Errorf("manifestcache: pending %s: manifest checksum mismatch", path)
	}
	m, err = manifest.FromJSON(f.Manifest)
	if err != nil {
		return Pending{}, nil, false, fmt.Errorf("manifestcache: pending %s: its manifest can't be read: %w", path, err)
	}
	return f.Pending, m, true, nil
}

// RemovePending removes k's pending version. None is no error. One a read
// refuses is kept as it is (keep.MustKeep, #3170 review, round 3), and is
// the error: it refused only a later release's.
func (s *Store) RemovePending(k Key) error {
	if err := s.pendingRecord(k).Remove(nil); err != nil {
		return fmt.Errorf("manifestcache: remove pending: %w", err)
	}
	return nil
}
