package manifestcache

import "path/filepath"

// EntryPath is the file the store keeps k's entry in. Removing it is the way
// past a refusal of the entry, or of the version it describes, for a writer
// that can't read its manifests (#1784): with no entry the next cycle has no
// record of the dataset, and uploads every file as a full version of a new
// one.
func (s *Store) EntryPath(k Key) string {
	return filepath.Join(s.dir, k.filename())
}
