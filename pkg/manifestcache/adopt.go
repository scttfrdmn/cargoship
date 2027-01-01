package manifestcache

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// ErrNotAnEntry is returned, wrapped, by Adopt for a file at from's entry path
// that isn't an entry for from: it isn't a JSON object, or it records another
// key. Adopt leaves it where it is.
var ErrNotAnEntry = errors.New("manifestcache: not an entry for the key it is stored under")

// Adopt moves the entry stored under from to to, when to has none, and
// reports whether it moved one (#1939). An agent before v0.52.0 keyed the
// entry of a watch path given relative, such as "src", by the path as
// written, and one now keys it by the absolute path it backs up. Without the
// move, a writer that can't read its manifests found no entry after the
// upgrade and started a new dataset.
//
// It holds to's entry lock, as Save does, so it never replaces an entry: one
// already under to, of a cycle since, is the newer record. The entry is moved
// as it is but for its key, which becomes to, and Load judges it under to as
// under any key. from's entry is removed once to's is installed; an error
// removing it is returned with moved true, and the entry left under from is
// moved no more, as to has one.
//
// With nothing under from it returns before it takes the lock, whose file it
// would create (#1961 review): in a cache directory the agent can't write, or
// none, as on a fresh install, there is nothing to move, and the cycle isn't
// refused for an entry that doesn't exist. What is under from is read again
// under the lock.
//
// #3166 review round 3: an entry the format floor refuses, as a release
// before v0.58.0 or a later one wrote it, it refuses, with the refusal every
// read of it makes (entryFloor), and leaves as it is, before it takes the
// lock, and again on the read under it. It moved it, rewritten, and the
// cycle then refused the entry under to, a file it had written itself.
func (s *Store) Adopt(from, to Key) (moved bool, err error) {
	if from == to {
		return false, nil
	}
	src := filepath.Join(s.dir, from.filename())
	if _, err := os.Lstat(src); os.IsNotExist(err) {
		return false, nil
	}
	if data, err := os.ReadFile(src); err == nil { // #nosec G304 -- dir + a digest-derived name
		if err := entryFloor(src, data); err != nil {
			return false, err
		}
	}
	unlock, err := s.lockEntry(to)
	if err != nil {
		return false, err
	}
	defer func() { err = errors.Join(err, unlock()) }()
	dst := filepath.Join(s.dir, to.filename())
	switch _, err := os.Lstat(dst); {
	case err == nil:
		return false, nil
	case !os.IsNotExist(err):
		return false, fmt.Errorf("manifestcache: adopt entry: %w", err)
	}
	data, err := os.ReadFile(src) // #nosec G304 -- dir + a digest-derived name
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("manifestcache: adopt entry: %w", err)
	}
	if err := entryFloor(src, data); err != nil {
		return false, err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return false, fmt.Errorf("%w: %s: %w", ErrNotAnEntry, src, err)
	}
	var key Key
	if err := json.Unmarshal(fields["key"], &key); err != nil || key != from {
		return false, fmt.Errorf("%w: %s records another key", ErrNotAnEntry, src)
	}
	if fields["key"], err = json.Marshal(to); err != nil {
		return false, fmt.Errorf("manifestcache: adopt entry: %w", err)
	}
	if data, err = json.Marshal(fields); err != nil {
		return false, fmt.Errorf("manifestcache: adopt entry: %w", err)
	}
	if err := s.install(to, data); err != nil {
		return false, err
	}
	if err := os.Remove(src); err != nil && !os.IsNotExist(err) {
		return true, fmt.Errorf("manifestcache: adopt entry: remove %s: %w", src, err)
	}
	return true, nil
}
