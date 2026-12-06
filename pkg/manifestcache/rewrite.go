package manifestcache

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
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
}

// rewritesFile is a source's Rewrites as stored.
type rewritesFile struct {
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

// LoadRewrites returns the versions k's writer found rewritten and built
// on, and none when nothing is recorded. An error is a record that is there
// but can't be used: unreadable, corrupt, for another key, or naming a
// version without its upload ID or any object.
func (s *Store) LoadRewrites(k Key) ([]Rewrite, error) {
	path := s.RewritesPath(k)
	data, err := os.ReadFile(path) // #nosec G304 -- path is dir + a digest-derived name
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil, nil
	case err != nil:
		return nil, fmt.Errorf("manifestcache: read rewrites %s: %w", path, err)
	}
	var f rewritesFile
	if err := json.Unmarshal(data, &f); err != nil {
		return nil, fmt.Errorf("manifestcache: rewrites %s is corrupt: %w", path, err)
	}
	if f.Key != k {
		return nil, fmt.Errorf("manifestcache: rewrites %s doesn't record this source's versions", path)
	}
	for _, r := range f.Rewrites {
		if r.UploadID == "" || len(r.Objects) == 0 {
			return nil, fmt.Errorf("manifestcache: rewrites %s records a version without its upload ID or objects", path)
		}
	}
	return f.Rewrites, nil
}

// SaveRewrites records rs as the versions k's writer found rewritten and
// built on. None removes the record. It writes a new file, 0600, then
// renames it into place, as Save does, so a crash leaves the record before
// it.
func (s *Store) SaveRewrites(k Key, rs []Rewrite) error {
	if len(rs) == 0 {
		if err := os.Remove(s.RewritesPath(k)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("manifestcache: remove rewrites: %w", err)
		}
		return nil
	}
	out := make([]Rewrite, len(rs))
	for i, r := range rs {
		r.At = r.At.UTC()
		r.Objects = slices.Sorted(slices.Values(r.Objects))
		out[i] = r
	}
	data, err := json.Marshal(rewritesFile{Key: k, Rewrites: out})
	if err != nil {
		return fmt.Errorf("manifestcache: marshal rewrites: %w", err)
	}
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return fmt.Errorf("manifestcache: create cache dir: %w", err)
	}
	tmp, err := os.CreateTemp(s.dir, ".rewrites-*.tmp")
	if err != nil {
		return fmt.Errorf("manifestcache: create rewrites: %w", err)
	}
	name := tmp.Name()
	_, werr := tmp.Write(data)
	if cerr := tmp.Close(); werr == nil {
		werr = cerr
	}
	if werr != nil {
		_ = os.Remove(name)
		return fmt.Errorf("manifestcache: write rewrites: %w", werr)
	}
	if err := os.Rename(name, s.RewritesPath(k)); err != nil {
		_ = os.Remove(name)
		return fmt.Errorf("manifestcache: install rewrites: %w", err)
	}
	return nil
}
