package manifestcache

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// Like returns the keys of the entries in the store that are k's but for
// their source path, for which same reports true (#1973). A writer that
// finds no entry for its source starts a new dataset of it, and one keyed
// by another spelling of the same directory, as on a volume that compares
// names without case, is the dataset it would have continued. Only the
// store's directory is read, never S3.
//
// The entry of the version written last comes first, as a sync picks the
// dataset written last among a root's (#2034 review L1): by its manifest's
// created_at, or, for one that doesn't record it, by when the entry was
// cached, then by source path.
//
// An entry is a regular file named for its key's digest, as Save names it,
// that records that key. Anything else in the directory, as a file that
// isn't an entry or one recording another key, is skipped, as is an entry
// that can't be read: Like only names an entry, and Load judges one. A
// link or a FIFO isn't read, so Like can't block on one (#2034 review L3).
// A directory that doesn't exist holds none.
func (s *Store) Like(k Key, same func(sourcePath string) bool) ([]Key, error) {
	des, err := os.ReadDir(s.dir)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("manifestcache: list entries: %w", err)
	}
	type like struct {
		key Key
		at  time.Time
	}
	var found []like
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
			Key      Key             `json:"key"`
			CachedAt time.Time       `json:"cached_at"`
			Manifest json.RawMessage `json:"manifest"`
		}
		if json.Unmarshal(data, &e) != nil || e.Key.filename() != name {
			continue
		}
		o := e.Key
		if o.Bucket != k.Bucket || o.Prefix != k.Prefix || o.WriterID != k.WriterID || o.SourcePath == k.SourcePath ||
			!same(o.SourcePath) {
			continue
		}
		var m struct {
			CreatedAt time.Time `json:"created_at"`
		}
		if json.Unmarshal(e.Manifest, &m) != nil || m.CreatedAt.IsZero() {
			m.CreatedAt = e.CachedAt
		}
		found = append(found, like{key: o, at: m.CreatedAt})
	}
	slices.SortFunc(found, func(a, b like) int {
		if c := b.at.Compare(a.at); c != 0 {
			return c
		}
		return strings.Compare(a.key.SourcePath, b.key.SourcePath)
	})
	keys := make([]Key, 0, len(found))
	for _, f := range found {
		keys = append(keys, f.key)
	}
	return keys, nil
}
