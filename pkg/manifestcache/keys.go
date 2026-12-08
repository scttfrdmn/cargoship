package manifestcache

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// Like returns the keys of the entries in the store that are k's but for
// their source path, for which same reports true, sorted by source path
// (#1973). A writer that finds no entry for its source starts a new dataset
// of it, and one keyed by another spelling of the same directory, as on a
// volume that compares names without case, is the dataset it would have
// continued. Only the store's directory is read, never S3.
//
// An entry is a regular file named for its key's digest, as Save names it,
// that records that key. Anything else in the directory, as a file that
// isn't an entry or one recording another key, is skipped, as is an entry
// that can't be read: Like only names an entry, and Load judges one. A
// directory that doesn't exist holds none.
func (s *Store) Like(k Key, same func(sourcePath string) bool) ([]Key, error) {
	des, err := os.ReadDir(s.dir)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("manifestcache: list entries: %w", err)
	}
	var keys []Key
	for _, de := range des {
		name := de.Name()
		digest, isEntry := strings.CutSuffix(name, ".json")
		if !isEntry || !de.Type().IsRegular() || len(digest) != 32 {
			continue
		}
		if _, err := hex.DecodeString(digest); err != nil {
			continue
		}
		data, err := os.ReadFile(filepath.Join(s.dir, name)) // #nosec G304 -- dir + an entry's digest name
		if err != nil {
			continue
		}
		var e struct {
			Key Key `json:"key"`
		}
		if json.Unmarshal(data, &e) != nil || e.Key.filename() != name {
			continue
		}
		o := e.Key
		if o.Bucket != k.Bucket || o.Prefix != k.Prefix || o.WriterID != k.WriterID || o.SourcePath == k.SourcePath ||
			!same(o.SourcePath) {
			continue
		}
		keys = append(keys, o)
	}
	slices.SortFunc(keys, func(a, b Key) int { return strings.Compare(a.SourcePath, b.SourcePath) })
	return keys, nil
}
