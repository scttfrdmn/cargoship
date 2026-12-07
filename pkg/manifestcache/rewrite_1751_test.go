package manifestcache

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestRewrites_RoundTrip: the versions a writer found rewritten read back
// for its key only, sorted and in UTC, the file is the owner's alone, and
// saving none removes it (#1758 round 4).
func TestRewrites_RoundTrip(t *testing.T) {
	s, err := NewStore(t.TempDir())
	require.NoError(t, err)
	k := Key{Bucket: "b", Prefix: "writers/w1", SourcePath: "/data", WriterID: "w1"}

	rs, err := s.LoadRewrites(k)
	require.NoError(t, err)
	assert.Empty(t, rs, "nothing recorded yet")
	require.NoError(t, s.SaveRewrites(k, nil), "removing a record that isn't there is no error")

	at := time.Date(2026, 12, 6, 10, 0, 0, 0, time.FixedZone("PST", -8*3600))
	require.NoError(t, s.SaveRewrites(k, []Rewrite{{UploadID: "v1", At: at, Objects: []string{"p/uploads/v1/b", "p/uploads/v1/a"}}}))
	rs, err = s.LoadRewrites(k)
	require.NoError(t, err)
	require.Len(t, rs, 1)
	assert.Equal(t, "v1", rs[0].UploadID)
	assert.True(t, rs[0].At.Equal(at))
	assert.Equal(t, []string{"p/uploads/v1/a", "p/uploads/v1/b"}, rs[0].Objects)
	if runtime.GOOS != "windows" {
		fi, err := os.Stat(s.RewritesPath(k))
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0o600), fi.Mode().Perm())
	}
	leftovers, err := filepath.Glob(filepath.Join(s.Dir(), ".rewrites-*"))
	require.NoError(t, err)
	assert.Empty(t, leftovers, "the temporary file is renamed into place")
	entries, err := filepath.Glob(filepath.Join(s.Dir(), "*.json"))
	require.NoError(t, err)
	assert.Empty(t, entries, "a record of rewrites is never taken for an entry")

	other := k
	other.WriterID = "w2"
	rs, err = s.LoadRewrites(other)
	require.NoError(t, err)
	assert.Empty(t, rs, "another key has its own record")

	require.NoError(t, s.SaveRewrites(k, nil))
	_, err = os.Stat(s.RewritesPath(k))
	assert.ErrorIs(t, err, os.ErrNotExist, "saving none removes the record")
}

// TestRewrites_UnusableIsAnError: a record that is corrupt, for another key,
// or names a version without its upload ID or objects is an error, never no
// record (#1758 round 4): the caller can't vouch for the versions it named.
func TestRewrites_UnusableIsAnError(t *testing.T) {
	k := Key{Bucket: "b", Prefix: "writers/w1", SourcePath: "/data", WriterID: "w1"}
	for name, body := range map[string]string{
		"corrupt":        "{not json",
		"another key's":  `{"key":{"bucket":"other"},"rewrites":[{"upload_id":"v1","objects":["k"]}]}`,
		"no upload ID":   `{"key":` + keyJSON(t, k) + `,"rewrites":[{"objects":["k"]}]}`,
		"no objects":     `{"key":` + keyJSON(t, k) + `,"rewrites":[{"upload_id":"v1"}]}`,
		"a list of none": `{"key":` + keyJSON(t, k) + `,"rewrites":[{"upload_id":"v1","objects":[]}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			s, err := NewStore(t.TempDir())
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(s.RewritesPath(k), []byte(body), 0o600))
			rs, err := s.LoadRewrites(k)
			require.Error(t, err)
			assert.Nil(t, rs)
		})
	}
	t.Run("a directory", func(t *testing.T) {
		s, err := NewStore(t.TempDir())
		require.NoError(t, err)
		require.NoError(t, os.Mkdir(s.RewritesPath(k), 0o700))
		_, err = s.LoadRewrites(k)
		require.Error(t, err)
	})
}

// TestSaveRewrites_NoDir: a cache dir that can't be made fails the save.
func TestSaveRewrites_NoDir(t *testing.T) {
	file := filepath.Join(t.TempDir(), "file")
	require.NoError(t, os.WriteFile(file, nil, 0o600))
	s := &Store{dir: filepath.Join(file, "cache")}
	err := s.SaveRewrites(Key{Bucket: "b"}, []Rewrite{{UploadID: "v1", Objects: []string{"k"}}})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "create cache dir")
}

// keyJSON is k as a record stores it.
func keyJSON(t *testing.T, k Key) string {
	t.Helper()
	b, err := json.Marshal(k)
	require.NoError(t, err)
	return string(b)
}
