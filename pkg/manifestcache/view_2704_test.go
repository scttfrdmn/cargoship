package manifestcache

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// cleanedChain2704 is a dataset under x//y, newest first: v1, a direct
// upload before #2052, which stored its file at x/y/uploads/v1/files/a.txt,
// the prefix as path.Join cleaned it, and v2, built on it.
func cleanedChain2704() []*manifest.Manifest {
	return []*manifest.Manifest{
		{Version: "2.3", UploadID: "v2", DatasetID: "v1", VersionOrdinal: 2, PreviousManifestID: "v1", Bucket: "b",
			Prefix: "x//y", SourcePath: "/src", Files: []manifest.FileEntry{{Path: "/src/b.txt", S3Key: "x/y/uploads/v2/files/b.txt", Size: 1}}},
		{Version: "2.3", UploadID: "v1", DatasetID: "v1", VersionOrdinal: 1, Bucket: "b", Prefix: "x//y",
			SourcePath: "/src", Files: []manifest.FileEntry{{Path: "/src/a.txt", S3Key: "x/y/uploads/v1/files/a.txt", Size: 1}}},
	}
}

// copiedChain2704 is a dataset at y, newest first: v1, written under x and
// copied to y, which records x and keys its file there (#2151), and v2,
// built on it at y.
func copiedChain2704() []*manifest.Manifest {
	const v1, v2 = "20261209-0000000000000001", "20261209-0000000000000002"
	return []*manifest.Manifest{
		{Version: manifest.ManifestVersion, UploadID: v2, Bucket: "b", Prefix: "y", SourcePath: "/src", PreviousManifestID: v1,
			SyncType: manifest.SyncTypeIncremental, Files: []manifest.FileEntry{{Path: "/src/new.txt",
				S3Key: manifest.UploadKey("y", v2, "files/new.txt"), Size: 1}}},
		{Version: manifest.ManifestVersion, UploadID: v1, Bucket: "b", Prefix: "x", SourcePath: "/src",
			Files: []manifest.FileEntry{{Path: "/src/old.txt", S3Key: manifest.UploadKey("x", v1, "files/old.txt"), Size: 1}}},
	}
}

// TestStore_AViewsKeysAreReadAsItWasSaved pins #2704. Save stored the merged
// view of a write-only writer's dataset as its JSON, which drops what the
// view knew of its older versions' entries: that v1's key is where a direct
// upload before #2052 stored it under x//y cleaned, or that v1 records the
// prefix it was copied from. Load read the view back from that alone, so
// the writer's checks of the data the cache names resolved the key by the
// newest version's prefix, at x//y/x/y/uploads/v1/files/a.txt, which was
// never written: it took the file for lost, and uploaded a full version.
// The entry keeps the view's state now, through RecordChain, and through
// the next cycle's view merged over the one Load read back.
func TestStore_AViewsKeysAreReadAsItWasSaved(t *testing.T) {
	for _, tc := range []struct {
		name, read, key, want string
		chain                 []*manifest.Manifest
	}{
		{name: "a file stored under the prefix cleaned", chain: cleanedChain2704(), read: "x//y",
			key: "x/y/uploads/v1/files/a.txt", want: "x/y/uploads/v1/files/a.txt"},
		{name: "a version copied from another prefix", chain: copiedChain2704(), read: "y",
			key:  manifest.UploadKey("x", "20261209-0000000000000001", "files/old.txt"),
			want: manifest.UploadKey("y", "20261209-0000000000000001", "files/old.txt")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newTestStore(t)
			k := testKey()
			view := manifest.MergeView(tc.chain)
			require.Equal(t, tc.want, manifest.NewObjectKeys(view, tc.read).Key(tc.key), "the view reads it where it is")
			require.NoError(t, s.Save(k, view, "test"))

			got, err := s.Load(k, 0)
			require.NoError(t, err)
			assert.Equal(t, tc.want, manifest.NewObjectKeys(got, tc.read).Key(tc.key), "read back, so does the cache's")

			require.NoError(t, s.RecordChain(k, view.UploadID, []string{tc.chain[0].UploadID, tc.chain[1].UploadID}, nil))
			got, err = s.Load(k, 0)
			require.NoError(t, err)
			assert.Equal(t, tc.want, manifest.NewObjectKeys(got, tc.read).Key(tc.key), "after RecordChain")

			// The next cycle saves its version merged over the view Load read
			// back (cacheEffective).
			next := &manifest.Manifest{Version: manifest.ManifestVersion, UploadID: "20261209-0000000000000009", Bucket: "b",
				Prefix: view.Prefix, SourcePath: "/src", PreviousManifestID: view.UploadID, DeletedPaths: []string{"/src/gone.txt"}}
			require.NoError(t, s.Save(k, manifest.MergeView([]*manifest.Manifest{next, got}), "test"))
			got, err = s.Load(k, 0)
			require.NoError(t, err)
			assert.Equal(t, tc.want, manifest.NewObjectKeys(got, tc.read).Key(tc.key), "and the next cycle's")
		})
	}
}

// TestStore_RefusesAViewThatIsntTheEntrys pins that the view's state is
// held to its digest, and to its manifest, as the manifest is to its own
// (#2704): an entry whose state doesn't match fails Load, and the caller
// uploads a full version, as for any entry it can't trust. The #2704
// review, 3: and by one rule. Every other read of the entry, the one
// RecordChain, Refresh, RecordPruned and Save make of the entry they
// replace, checked the digest alone, so a state of another manifest, which
// Load refuses, was carried forward: RecordChain wrote over it as it was,
// and Save built the next version's chain on it.
func TestStore_RefusesAViewThatIsntTheEntrys(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*Entry)
	}{
		{"its state changed after its digest", func(e *Entry) { e.View = json.RawMessage(`{"merged":true}`) }},
		{"a digest with no state", func(e *Entry) { e.View = nil }},
		{"a state with no digest", func(e *Entry) { e.ViewSHA256 = "" }},
		{"a state of another manifest", func(e *Entry) {
			e.View = json.RawMessage(`{"files":[{"index":0,"path":"/src/other.txt","s3_key":"x/y/uploads/v1/files/a.txt","cleaned_key":true}]}`)
			e.ViewSHA256 = sha256Hex(e.View)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newTestStore(t)
			k := testKey()
			require.NoError(t, s.Save(k, manifest.MergeView(cleanedChain2704()), "test"))
			path := filepath.Join(s.Dir(), k.filename())
			data, err := os.ReadFile(path)
			require.NoError(t, err)
			var e Entry
			require.NoError(t, json.Unmarshal(data, &e))
			require.NotEmpty(t, e.View, "the view's state is kept")
			e.Chain = []string{"v2", "v1"}
			tc.mutate(&e)
			data, err = json.Marshal(e)
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(path, data, 0o600))

			m, err := s.Load(k, 0)
			require.Error(t, err)
			assert.Nil(t, m)
			_, _, err = s.LoadExpired(k)
			assert.Error(t, err)
			assert.Error(t, s.RecordChain(k, "v2", []string{"v2", "v1"}, nil), "nor is it written over as it is")

			next := &manifest.Manifest{Version: "2.3", UploadID: "v3", DatasetID: "v1", VersionOrdinal: 3, PreviousManifestID: "v2",
				Bucket: "b", Prefix: "x//y", SourcePath: "/src", DeletedPaths: []string{"/src/gone.txt"}}
			require.NoError(t, s.Save(k, next, "test"))
			_, rec, err := s.LoadRecorded(k, 0)
			require.NoError(t, err)
			assert.Empty(t, rec.Chain, "nor is the next version's chain built on it")
		})
	}
}

// TestStore_AnEntryWithNoViewIsReadAsBefore pins that an entry that keeps
// no view state, as one written before #2704, is read from its manifest
// alone, as before, and a manifest with nothing more saves none.
func TestStore_AnEntryWithNoViewIsReadAsBefore(t *testing.T) {
	s := newTestStore(t)
	k := testKey()
	require.NoError(t, s.Save(k, testManifest(), "test"))
	data, err := os.ReadFile(filepath.Join(s.Dir(), k.filename()))
	require.NoError(t, err)
	var e Entry
	require.NoError(t, json.Unmarshal(data, &e))
	assert.Empty(t, e.View)
	assert.Empty(t, e.ViewSHA256)

	writeRawEntry(t, s, k, func(e *Entry) { e.CachedAt = time.Now().UTC() })
	m, err := s.Load(k, 0)
	require.NoError(t, err)
	assert.Equal(t, testManifest().UploadID, m.UploadID)
}
