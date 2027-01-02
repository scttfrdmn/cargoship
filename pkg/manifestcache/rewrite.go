package manifestcache

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/scttfrdmn/cargoship/internal/floor"
	"github.com/scttfrdmn/cargoship/internal/keep"
)

// Rewrite is what a write-only writer's cycle found stored of a version
// rewritten since the writer cached it, as `cargoship balance --execute`
// rewrites one, when it built on that version (#1751, #1758 review). The
// writer can't read the stored manifest, so this listing is all it knows of
// the version's data. Every later cycle checks that each object in it is
// still stored, while the dataset chains through the version.
type Rewrite struct {
	// UploadID is the rewritten version.
	UploadID string `json:"upload_id"`
	// At is when the cycle listed it.
	At time.Time `json:"at"`
	// Objects are the data objects stored under the version's roots then,
	// sorted.
	Objects []string `json:"objects"`
	// Files is how many stored files the dataset as cached read from under
	// the version's roots when every one of Objects held one of them, and 0
	// when that isn't known (#1801). It is known when the version was
	// recorded as the one the cycle built on: the dataset as of a version
	// reads every file the version stores. While the dataset still reads as
	// many, no object of Objects holds only files it no longer reads, so a
	// prune that removes the version's manifest keeps every one of them.
	Files int `json:"files,omitempty"`
	// Listed is the newest time S3 listed an object under the version's
	// roots as written when the cycle listed Objects, and zero when that
	// isn't known (#1847 review round 2). It is S3's time, not this
	// machine's: a balance since stores chunks S3 lists as written then or
	// after.
	Listed time.Time `json:"listed,omitzero"`
	// Manifests are the version's final manifests S3 listed then, by key,
	// with the ETag it listed each with, and none when that isn't known
	// (#1859). A writer that can't read its manifests takes the version's
	// data as rewritten while a balance's chunks stand in for what it moved,
	// so the record says which manifest is the rewrite's: another one
	// listed later, with no balance chunk stored since, was written over it.
	// It is optional, so it needs no schema bump: a build that doesn't know
	// it drops it.
	//
	// #2005 review: they are the manifests the writer first recorded of the
	// version, which a later record of it keeps, not the ones listed then:
	// a record vouches for the manifest as first seen. Review round 3: until
	// a cycle judges a compaction of the version, whose manifests it records
	// as listed, the new first sight. The compaction's backup is a copy of
	// the manifest recorded before, and stays beside it.
	Manifests map[string]string `json:"manifests,omitempty"`
	// ManifestSizes are the sizes S3 listed each of Manifests with, by key
	// (#2005 review F2). A `dataset prune` that compacts the version leaves
	// a backup of the manifest it replaces, of that size, so the writer
	// tells the compaction's manifest from one written over the recorded
	// one, as #1830 tells it from the entry's stamp, by the backup's size: a
	// copy keeps an object's size, not always its ETag. Optional, as
	// Manifests is.
	ManifestSizes map[string]int64 `json:"manifest_sizes,omitempty"`
	// Compacted is set when Manifests are those of a compaction of the
	// version a cycle judged (#2005 review round 3), or of a balance since.
	// The backup beside them is a copy of the manifest recorded before, so
	// it no longer tells an expiry that the version builds on nothing: this
	// does, while the backup is listed. Optional, as Manifests is.
	Compacted bool `json:"compacted,omitempty"`
}

// rewritesFile is a source's Rewrites as stored.
type rewritesFile struct {
	Floor    string    `json:"format_floor"` // floor.Mark (#3166)
	Key      Key       `json:"key"`
	Rewrites []Rewrite `json:"rewrites"`
}

// rewritesSuffix names a source's Rewrites file. It isn't ".json", so it is
// never taken for an entry.
const rewritesSuffix = ".rewrites"

// RewritesPath is the file the store keeps k's Rewrites in.
func (s *Store) RewritesPath(k Key) string {
	return filepath.Join(s.dir, strings.TrimSuffix(k.filename(), ".json")+rewritesSuffix)
}

// maxRewritesBytes bounds what a record's read takes in, and what
// SaveRewrites writes. A record lists every data object of the versions it
// names, about 80 bytes a key, so it is sized for versions of some 200,000
// chunks between them, not for the few hundred bytes of a LastScan.
const maxRewritesBytes = 16 << 20

// LoadRewrites returns the versions k's writer found rewritten and built
// on, and none when nothing is recorded. An error is a record that is there
// but can't be used: not a regular file (a link there is never followed),
// unreadable, larger than maxRewritesBytes, corrupt, for another key, or
// naming a version without its upload ID or any object. It is opened as
// LoadLastScan opens its record (#1758 round 5): without following a link,
// without blocking on a FIFO, and checked through the open file.
func (s *Store) LoadRewrites(k Key) ([]Rewrite, error) {
	path := s.RewritesPath(k)
	r, err := openRecord(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil, nil
	case err != nil:
		return nil, fmt.Errorf("manifestcache: rewrites %s isn't read (a link there isn't followed): %w", path, err)
	}
	defer func() { _ = r.Close() }() // read-only: a close error loses nothing
	fi, err := r.Stat()
	switch {
	case err != nil:
		return nil, fmt.Errorf("manifestcache: rewrites %s: %w", path, err)
	case !fi.Mode().IsRegular():
		return nil, fmt.Errorf("manifestcache: rewrites %s is not a regular file (%v), so it isn't read", path, fi.Mode().Type())
	}
	data, err := io.ReadAll(io.LimitReader(r, maxRewritesBytes+1))
	switch {
	case err != nil:
		return nil, fmt.Errorf("manifestcache: read rewrites %s: %w", path, err)
	case len(data) > maxRewritesBytes:
		return nil, fmt.Errorf("manifestcache: rewrites %s is larger than %d bytes, so it isn't read", path, maxRewritesBytes)
	}
	if err := floor.CheckJSON("manifestcache: rewrites "+path, data); err != nil { // #3166
		return nil, err
	}
	// #3170 review, round 4, rule A: the floor's check above comes first;
	// what it lets through is this release's, and a body that doesn't
	// decode, or check, is damage (keep.AsDamaged).
	var f rewritesFile
	if err := json.Unmarshal(data, &f); err != nil {
		return nil, keep.AsDamaged(fmt.Errorf("manifestcache: rewrites %s is corrupt: %w", path, err))
	}
	if err := refuseIncomplete("rewrites "+path, data, &f); err != nil { // #3170
		return nil, err
	}
	if f.Key != k {
		return nil, keep.AsDamaged(fmt.Errorf("manifestcache: rewrites %s doesn't record this source's versions", path))
	}
	for _, r := range f.Rewrites {
		if r.UploadID == "" || len(r.Objects) == 0 {
			return nil, keep.AsDamaged(fmt.Errorf("manifestcache: rewrites %s records a version without its upload "+
				"ID or objects", path))
		}
	}
	return f.Rewrites, nil
}

// SaveRewrites records rs as the versions k's writer found rewritten and
// built on. None removes the record. It writes a new file, 0600, then
// renames it into place, as Save does, so a crash leaves the record before
// it. A record larger than LoadRewrites reads isn't written. #3170 review,
// round 3: one a read refuses is neither written over nor removed
// (keep.MustKeep), and is the error: it refused only a later release's.
func (s *Store) SaveRewrites(k Key, rs []Rewrite) error {
	path := s.RewritesPath(k)
	if len(rs) == 0 {
		if err := s.rewritesRecord(k).Remove(nil); err != nil {
			return fmt.Errorf("manifestcache: remove rewrites: %w", err)
		}
		return nil
	}
	out := make([]Rewrite, len(rs))
	for i, r := range rs {
		r.At, r.Listed = r.At.UTC(), r.Listed.UTC()
		r.Objects = slices.Sorted(slices.Values(r.Objects))
		out[i] = r
	}
	data, err := json.Marshal(rewritesFile{Floor: floor.Mark, Key: k, Rewrites: out})
	if err != nil {
		return fmt.Errorf("manifestcache: marshal rewrites: %w", err)
	}
	if len(data) > maxRewritesBytes {
		return fmt.Errorf("manifestcache: rewrites %s would be %d bytes, more than the %d it is read up to", path,
			len(data), maxRewritesBytes)
	}
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return fmt.Errorf("manifestcache: create cache dir: %w", err)
	}
	return s.rewritesRecord(k).Replace(func() error { return s.installRewrites(path, data) })
}

// ClearRewrites removes k's record of the versions its writer found
// rewritten once a full version is stored, which S3's stamp of its
// manifest confirms: it builds on no version, so the record names none it
// needs (#1758 round 4). #3170 review, round 4, rule C: the record is a
// cache's (keep.KindCache), and that full version is what holds it in its
// place, so this release's own older form of it, and a damaged one, is
// removed too, and the removal is noted for TakeReplaced
// (keep.Record.RemoveSound): round 3 kept one, and while it was there and
// couldn't be read, every cycle uploaded every file again as a full
// version. One a later release wrote, and one it can't read, is kept, and
// is the error.
func (s *Store) ClearRewrites(k Key) error {
	note, err := s.rewritesRecord(k).RemoveSound(nil)
	s.noteReplaced(k, note)
	if err != nil {
		return fmt.Errorf("manifestcache: remove rewrites: %w", err)
	}
	return nil
}

// rewritesRecord is the keep.Record of k's Rewrites (#3170 review, round
// 3), read as LoadRewrites reads it.
func (s *Store) rewritesRecord(k Key) keep.Record {
	return keep.Record{Name: keep.Rewrites, What: "the manifest cache's record of the versions found rewritten",
		Path: s.RewritesPath(k), Read: func() error {
			_, err := s.LoadRewrites(k)
			return err
		}, WayOn: cacheWayOn("remove it: while it is there and can't be read, each cycle uploads every file again " +
			"as a full version")}
}

// installRewrites writes data, a Rewrites record's encoding, as the record
// at path, through a temp file and a rename, synced. SaveRewrites calls it
// through the record's keep.Record.
func (s *Store) installRewrites(path string, data []byte) error {
	tmp, err := os.CreateTemp(s.dir, ".rewrites-*.tmp")
	if err != nil {
		return fmt.Errorf("manifestcache: create rewrites: %w", err)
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
		return fmt.Errorf("manifestcache: write rewrites: %w", werr)
	}
	if err := os.Rename(name, path); err != nil {
		_ = os.Remove(name)
		return fmt.Errorf("manifestcache: install rewrites %s: %w", path, err)
	}
	_ = s.fsync.SyncDir(s.dir) // best-effort once the record is in place (#2960 review round 2)
	return nil
}
