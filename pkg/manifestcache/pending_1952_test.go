package manifestcache

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestPending_RoundTrip pins #1952's record of a version a cycle couldn't
// confirm it stored: it reads back for its key only, with the version's
// manifest, the file is the owner's alone and never taken for an entry, and
// removing it, or one that isn't there, is no error.
func TestPending_RoundTrip(t *testing.T) {
	s := newTestStore(t)
	k := testKey()
	_, _, ok, err := s.LoadPending(k)
	require.NoError(t, err)
	assert.False(t, ok, "nothing recorded yet")
	require.NoError(t, s.RemovePending(k), "removing a record that isn't there is no error")

	sent := manifest.ObjectStamp{Key: "base/writers/lab-nas-1/uploads/v2/manifest.json.gz", Size: 512, ETag: `"0123"`}
	require.NoError(t, s.SavePending(k, Pending{Base: "v1", Sent: sent, KMS: true}, testManifest()))
	p, m, ok, err := s.LoadPending(k)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, Pending{Base: "v1", Sent: sent, KMS: true}, p)
	assert.Equal(t, testManifest().UploadID, m.UploadID)
	assert.Equal(t, testManifest().Files, m.Files)
	if runtime.GOOS != "windows" {
		fi, err := os.Stat(s.PendingPath(k))
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0o600), fi.Mode().Perm(), "the manifest names every file of the version")
	}
	leftovers, err := filepath.Glob(filepath.Join(s.Dir(), ".pending-*"))
	require.NoError(t, err)
	assert.Empty(t, leftovers, "the temporary file is renamed into place")
	entries, err := filepath.Glob(filepath.Join(s.Dir(), "*.json"))
	require.NoError(t, err)
	assert.Empty(t, entries, "a pending version is never taken for an entry")

	other := k
	other.WriterID = "w2"
	_, _, ok, err = s.LoadPending(other)
	require.NoError(t, err)
	assert.False(t, ok, "another key has its own record")

	require.NoError(t, s.RemovePending(k))
	_, _, ok, err = s.LoadPending(k)
	require.NoError(t, err)
	assert.False(t, ok)
	require.Error(t, s.SavePending(k, Pending{Base: "v1"}, testManifest()), "a record names the key it was sent to")
	require.Error(t, s.SavePending(k, Pending{Sent: sent}, nil), "and the version's manifest")
}

// TestPending_UnusableIsAnError: a record that is corrupt, for another key,
// without a key, or whose manifest doesn't match its digest is an error,
// never a version to look for.
func TestPending_UnusableIsAnError(t *testing.T) {
	sent := manifest.ObjectStamp{Key: "p/uploads/v2/manifest.json.gz", Size: 1, ETag: `"e"`}
	for name, mutate := range map[string]func(f map[string]json.RawMessage){
		"corrupt":         nil,
		"for another key": func(f map[string]json.RawMessage) { f["key"] = json.RawMessage(`{"bucket":"other"}`) },
		"without a key":   func(f map[string]json.RawMessage) { f["pending"] = json.RawMessage(`{"base":"v1"}`) },
		"a manifest that isn't the one recorded": func(f map[string]json.RawMessage) {
			f["manifest_sha256"] = json.RawMessage(`"0000"`)
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := newTestStore(t)
			k := testKey()
			require.NoError(t, s.SavePending(k, Pending{Base: "v1", Sent: sent}, testManifest()))
			data := []byte("{not json")
			if mutate != nil {
				raw, err := os.ReadFile(s.PendingPath(k))
				require.NoError(t, err)
				var f map[string]json.RawMessage
				require.NoError(t, json.Unmarshal(raw, &f))
				mutate(f)
				data, err = json.Marshal(f)
				require.NoError(t, err)
			}
			require.NoError(t, os.WriteFile(s.PendingPath(k), data, 0o600))
			_, _, ok, err := s.LoadPending(k)
			require.Error(t, err)
			assert.False(t, ok)
		})
	}
}

// TestPending_Stored pins how #1952 tells, from a listing, that the object at
// a pending version's key is the manifest the cycle sent: its size, and the
// MD5 of its bytes as its ETag, quotes or not, unless the write was under a
// KMS key, whose ETag isn't one.
func TestPending_Stored(t *testing.T) {
	sent := manifest.ObjectStamp{Key: "p/uploads/v2/manifest.json.gz", Size: 512, ETag: `"0123abcd"`}
	plain, kms := Pending{Sent: sent}, Pending{Sent: sent, KMS: true}
	for _, tc := range []struct {
		name   string
		listed manifest.ObjectStamp
		plain  bool
		kms    bool
	}{
		{"the object sent", sent, true, true},
		{"its ETag without quotes", manifest.ObjectStamp{Key: sent.Key, Size: 512, ETag: "0123abcd"}, true, true},
		{"another ETag", manifest.ObjectStamp{Key: sent.Key, Size: 512, ETag: `"ffff"`}, false, true},
		{"another size", manifest.ObjectStamp{Key: sent.Key, Size: 513, ETag: sent.ETag}, false, false},
		{"another key", manifest.ObjectStamp{Key: "p/uploads/v3/manifest.json.gz", Size: 512, ETag: sent.ETag}, false, false},
	} {
		assert.Equal(t, tc.plain, plain.Stored(tc.listed), tc.name)
		assert.Equal(t, tc.kms, kms.Stored(tc.listed), tc.name+", under a KMS key")
	}
}
