package manifestcache

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// dedupChain2775 is #2745's dataset under x//y, newest first: u, a direct
// upload of a release before #2052 run with --enable-dedup, which stored
// a.txt under the prefix as path.Join cleaned it and recorded b.txt, a
// duplicate of it, at a.txt's key with their SHA-256; and v2, built on it,
// which deleted a.txt.
func dedupChain2775() []*manifest.Manifest {
	const key = "x/y/uploads/u/files/a.txt"
	s := sha256.Sum256([]byte("data"))
	sum := hex.EncodeToString(s[:])
	return []*manifest.Manifest{
		{Version: "2.4", UploadID: "v2", DatasetID: "u", Prefix: "x//y", Bucket: "b", SourcePath: "/src",
			PreviousManifestID: "u", SyncType: manifest.SyncTypeIncremental, DeletedPaths: []string{"/src/a.txt"},
			Files: []manifest.FileEntry{{Path: "/src/c.txt", S3Key: "uploads/v2/files/c.txt", Size: 1}}},
		{Version: "2.3", UploadID: "u", DatasetID: "u", Prefix: "x//y", Bucket: "b", SourcePath: "/src",
			ChecksumAlgorithm: manifest.ChecksumAlgorithmSHA256, Files: []manifest.FileEntry{
				{Path: "/src/a.txt", S3Key: key, Size: 4, Checksum: sum},
				{Path: "/src/b.txt", S3Key: key, Size: 4, IsDuplicate: true, Checksum: sum, DuplicateOfHash: sum}}},
	}
}

// TestStore_AViewStateOfAnotherBuildIsntTrusted pins the #2775 review,
// round 4, 2. An entry whose view state an earlier build saved, before it
// kept a duplicate's binding, read #2745's duplicate under the prefix as
// typed, where nothing is stored, and each cycle merged over it kept that.
// Load refuses such an entry now, and LoadIdentity still names its dataset,
// so a write-only writer uploads a full version of it, and one that reads
// S3 merges the view from its versions again: saved over the entry, it
// reads the duplicate in its root. An entry whose state a later build saved
// is refused as one a newer cargoship wrote (#1582).
func TestStore_AViewStateOfAnotherBuildIsntTrusted(t *testing.T) {
	const stored = "x/y/uploads/u/files/a.txt"
	for _, tc := range []struct {
		name    string
		version json.RawMessage
		newer   bool
	}{
		{name: "an earlier build's"},
		{name: "a later build's", version: json.RawMessage(`99`), newer: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newTestStore(t)
			k := testKey()
			view := manifest.MergeView(dedupChain2775())
			require.Equal(t, stored, manifest.NewObjectKeys(view, "x//y").Key(stored), "the view reads it in its root")
			require.NoError(t, s.Save(k, view, "test"))

			path := filepath.Join(s.Dir(), k.filename())
			data, err := os.ReadFile(path)
			require.NoError(t, err)
			var e Entry
			require.NoError(t, json.Unmarshal(data, &e))
			var state map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(e.View, &state))
			require.Contains(t, state, "version")
			delete(state, "version")
			if tc.version != nil {
				state["version"] = tc.version
			}
			e.View, err = json.Marshal(state)
			require.NoError(t, err)
			e.ViewSHA256 = sha256Hex(e.View)
			data, err = json.Marshal(e)
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(path, data, 0o600))

			m, err := s.Load(k, 0)
			require.Error(t, err, "%s view state was trusted", tc.name)
			assert.Nil(t, m)
			assert.Equal(t, tc.newer, errors.Is(err, ErrWrittenByNewerCargoship), "%v", err)
			if !tc.newer {
				id, err := s.LoadIdentity(k)
				require.NoError(t, err)
				assert.Equal(t, "u", id.DatasetID, "the entry still names its dataset")
			}

			require.NoError(t, s.Save(k, manifest.MergeView(dedupChain2775()), "test"))
			got, err := s.Load(k, 0)
			require.NoError(t, err)
			assert.Equal(t, stored, manifest.NewObjectKeys(got, "x//y").Key(stored), "rebuilt, it reads it in its root")
		})
	}
}
