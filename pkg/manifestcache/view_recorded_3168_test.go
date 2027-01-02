package manifestcache

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// editSavedView saves the merged view of copiedChain2704 for k, then
// rewrites the entry on disk as edit says, with both digests made to match,
// as a cache entry gone bad, or edited, would be. edit gets the entry's
// manifest JSON and view state, and returns them.
func editSavedView(t *testing.T, s *Store, k Key, edit func(m, state []byte) ([]byte, []byte)) {
	t.Helper()
	require.NoError(t, s.Save(k, manifest.MergeView(copiedChain2704()), "test"))
	path := filepath.Join(s.Dir(), k.filename())
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	var e Entry
	require.NoError(t, json.Unmarshal(data, &e))
	require.NotEmpty(t, e.View, "the view keeps a state")
	m, state := edit(bytes.Clone(e.Manifest), bytes.Clone(e.View))
	e.Manifest, e.ManifestSHA256 = m, sha256Hex(m)
	e.View, e.ViewSHA256 = state, sha256Hex(state)
	data, err = json.Marshal(e)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, data, 0o600))
}

// copiedKey2704 is the key v1 of copiedChain2704 records its file at, under
// x, the prefix it was written under before it was copied to y.
var copiedKey2704 = manifest.UploadKey("x", "20261209-0000000000000001", "files/old.txt")

// TestStore_RefusesAViewWhoseEntryIsRecordedOutsideItsChain pins the #3168
// review. The view of a dataset whose older version was copied from
// another prefix (#2151) keeps, in its state, the prefix each entry's
// version records, and its key is checked under that prefix. A state that
// names a prefix no version of the view's chain records, as the state lists
// them, is refused, key and all, so a cache entry gone bad, or edited, can't
// have a key taken under a prefix of its own choosing.
func TestStore_RefusesAViewWhoseEntryIsRecordedOutsideItsChain(t *testing.T) {
	recordedIn := []byte(`"recorded_in":{"prefix":"x"`)
	for _, tc := range []struct {
		name string
		edit func(m, state []byte) ([]byte, []byte)
	}{
		{"another prefix, its key under it", func(m, state []byte) ([]byte, []byte) {
			z := manifest.UploadKey("z", "20261209-0000000000000001", "files/old.txt")
			m = bytes.ReplaceAll(m, []byte(copiedKey2704), []byte(z))
			state = bytes.ReplaceAll(state, []byte(copiedKey2704), []byte(z))
			return m, bytes.ReplaceAll(state, recordedIn, []byte(`"recorded_in":{"prefix":"z"`))
		}},
		{"the version's prefix in another bucket", func(m, state []byte) ([]byte, []byte) {
			return m, bytes.ReplaceAll(state, []byte(`"recorded_in":{"prefix":"x","bucket":"b"}`),
				[]byte(`"recorded_in":{"prefix":"x","bucket":"other"}`))
		}},
		{"a state that lists no chain", func(m, state []byte) ([]byte, []byte) {
			var s map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(state, &s))
			delete(s, "chain")
			state, err := json.Marshal(s)
			require.NoError(t, err)
			return m, state
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, k := newTestStore(t), testKey()
			editSavedView(t, s, k, func(m, state []byte) ([]byte, []byte) {
				require.True(t, bytes.Contains(state, recordedIn), "the state records v1's prefix: %s", state)
				return tc.edit(m, state)
			})
			got, err := s.Load(k, 0)
			require.Error(t, err, "a view was read with a key recorded outside its chain")
			assert.Nil(t, got)
			assert.ErrorContains(t, err, "(ignoring)")
			_, _, err = s.LoadExpired(k)
			assert.Error(t, err, "LoadExpired")
		})
	}
}

// TestStore_RefusesAViewEntryWhoseKeyIsntOfItsRecordedPrefix pins the #3168
// review. A view's entry is checked under the prefix its state records it
// in by the one check FromJSON makes of every manifest's keys: a key that
// isn't a chunk key or a direct file's key under that prefix is refused, as
// it is in a manifest read on its own, though it is one under the view's.
func TestStore_RefusesAViewEntryWhoseKeyIsntOfItsRecordedPrefix(t *testing.T) {
	for _, tc := range []struct{ name, key string }{
		{"a direct file's key under the view's prefix", manifest.UploadKey("y", "20261209-0000000000000001", "files/old.txt")},
		{"a file at the recorded prefix's root, as before v0.31.0", "x/old.txt"},
		{"an s3:// URL", "s3://b/" + copiedKey2704},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, k := newTestStore(t), testKey()
			editSavedView(t, s, k, func(m, state []byte) ([]byte, []byte) {
				require.True(t, bytes.Contains(m, []byte(copiedKey2704)), "the view holds v1's key: %s", m)
				return bytes.ReplaceAll(m, []byte(copiedKey2704), []byte(tc.key)),
					bytes.ReplaceAll(state, []byte(copiedKey2704), []byte(tc.key))
			})
			got, err := s.Load(k, 0)
			require.Error(t, err, "a view was read with a key that isn't of the prefix it is recorded in")
			assert.Nil(t, got)
			assert.ErrorContains(t, err, tc.key)
			_, _, err = s.LoadExpired(k)
			assert.Error(t, err, "LoadExpired")
		})
	}
}
