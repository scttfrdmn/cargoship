package manifestcache

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/floor"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// chain2775 is a dataset under p, newest first: u, a full version, and v2,
// built on it, which deleted a.txt. Its view keeps a state (b.txt is of u,
// a version below the newest), whose key it reads under p.
func chain2775() []*manifest.Manifest {
	return []*manifest.Manifest{
		{Version: manifest.ManifestVersion, UploadID: "v2", DatasetID: "u", VersionOrdinal: 2, Prefix: "p", Bucket: "b",
			SourcePath: "/src", PreviousManifestID: "u", SyncType: manifest.SyncTypeIncremental,
			DeletedPaths: []string{"/src/a.txt"},
			Files:        []manifest.FileEntry{{Path: "/src/c.txt", S3Key: "p/uploads/v2/files/c.txt", Size: 1}}},
		{Version: manifest.ManifestVersion, UploadID: "u", DatasetID: "u", VersionOrdinal: 1, Prefix: "p", Bucket: "b",
			SourcePath: "/src", Files: []manifest.FileEntry{
				{Path: "/src/a.txt", S3Key: "p/uploads/u/files/a.txt", Size: 4},
				{Path: "/src/b.txt", S3Key: "p/uploads/u/files/b.txt", Size: 4}}},
	}
}

// TestStore_AViewStateOfAnotherBuildIsntTrusted pins the #2775 review,
// round 4, 2. An entry whose view state an earlier build saved, of another
// version than this build's, isn't trusted: Load refuses it, and
// LoadIdentity still names its dataset, so a write-only writer uploads a
// full version of it, and one that reads S3 merges the view from its
// versions again. #2848: so is an entry whose state a later build saved. It
// was refused as one a newer cargoship wrote (#1582), so after a downgrade
// every cycle of a write-only writer failed, though this build reads its
// manifest and the dataset it names. A view state is the cache's, read
// again from S3, and no format of the manifest's.
//
// #3168: LoadIdentity reads the manifest without its state, which records
// the prefix each entry's key is of. Of a view whose older version records
// another (#2151), that is a key this read can't judge: it names no dataset,
// and the refusal is the state's, no format floor's, so the writer uploads
// a full version as a new dataset, and no cycle is refused.
func TestStore_AViewStateOfAnotherBuildIsntTrusted(t *testing.T) {
	for _, tc := range []struct {
		name      string
		chain     func() []*manifest.Manifest
		read, key string
		version   json.RawMessage
		identity  string // the dataset LoadIdentity names, "" for none
	}{
		{name: "an earlier build's", chain: chain2775, read: "p", key: "p/uploads/u/files/b.txt", identity: "u"},
		{name: "a later build's", chain: chain2775, read: "p", key: "p/uploads/u/files/b.txt",
			version: json.RawMessage(`99`), identity: "u"},
		{name: "a later build's, of a view a relocated version is in", chain: copiedChain2704, read: "y",
			key: manifest.UploadKey("x", "20261209-0000000000000001", "files/old.txt"), version: json.RawMessage(`99`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newTestStore(t)
			k := testKey()
			view := manifest.MergeView(tc.chain())
			want := manifest.NewObjectKeys(view, tc.read).Key(tc.key)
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
			assert.False(t, errors.Is(err, ErrWrittenByNewerCargoship), "refused as a newer cargoship's entry: %v", err)
			assert.False(t, floor.Refused(err), "refused as below the format floor: %v", err)
			assert.ErrorContains(t, err, "(ignoring)")
			_, _, err = s.LoadExpired(k)
			require.Error(t, err, "%s view state was trusted", tc.name)
			assert.False(t, errors.Is(err, ErrWrittenByNewerCargoship), "LoadExpired: %v", err)
			id, err := s.LoadIdentity(k)
			if tc.identity == "" {
				require.Error(t, err, "the identity of a view its keys can't be judged in was read")
				assert.False(t, floor.Refused(err), "refused as below the format floor: %v", err)
				assert.ErrorContains(t, err, "view can't be read")
			} else {
				require.NoError(t, err)
				assert.Equal(t, tc.identity, id.DatasetID, "the entry still names its dataset")
			}

			require.NoError(t, s.Save(k, manifest.MergeView(tc.chain()), "test"))
			got, err := s.Load(k, 0)
			require.NoError(t, err)
			assert.Equal(t, want, manifest.NewObjectKeys(got, tc.read).Key(tc.key), "rebuilt, it reads it where it is")
		})
	}
}
