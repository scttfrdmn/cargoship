package manifest

import (
	"context"
	"errors"
	"testing"

	"github.com/aws/smithy-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// id2738 is the upload ID a manifest under x//y claims in #2738's cases.
const id2738 = "20261222-00000000000027a8"

// ownCleaned2738 is a direct version id2738 recorded under prefix, with its
// file a.txt where a direct upload before #2052 stored it, under the prefix
// as path.Join cleaned it, at key; and no checksum, as a planted manifest, or
// an upload made with --no-file-checksums, records it.
func ownCleaned2738(prefix, path, key string) *Manifest {
	return &Manifest{Version: "2.3", UploadID: id2738, DatasetID: id2738, Bucket: "b", Prefix: prefix, SourcePath: "/src",
		Files: []FileEntry{{Path: "/src/" + path, S3Key: key, Size: 1}}}
}

// TestMarkOwnCleanedRoots_AnUploadStoredAtTheCleanedPrefixOwnsItsRoot pins
// #2738. Since #2052 a version under x//y reads its own files where a direct
// upload before it stored them, x/y/uploads/<its id>/files/…, by its upload
// ID alone, with no checksum. A manifest planted under x//y that claims the
// ID of an upload stored at x/y read that upload's files. The root holds
// that upload's manifest, so the files are its: the version's are read under
// the prefix as typed, where nothing was stored, and refused, naming the
// manifest. A root that holds none, as a real upload before #2052 leaves
// it, is read as before, as it is when the listing can't tell.
func TestMarkOwnCleanedRoots_AnUploadStoredAtTheCleanedPrefixOwnsItsRoot(t *testing.T) {
	const files = "x/y/uploads/" + id2738 + "/files/a.txt"
	denied := &smithy.GenericAPIError{Code: "AccessDenied", Message: "denied"}
	for _, tc := range []struct {
		name, prefix, read, path, key string
		lister                        *treeLister
		held                          string // the manifest the refusal names, "" when the file is read
		listed                        bool   // whether anything is listed
	}{
		{name: "an upload stored at x/y with the ID", prefix: "x//y", read: "x//y", path: "a.txt", key: files,
			lister: &treeLister{keys: []string{"x/y/uploads/" + id2738 + "/manifest.json.gz", files}},
			held:   "x/y/uploads/" + id2738 + "/manifest.json.gz", listed: true},
		{name: "a partial manifest", prefix: "x//y", read: "x//y", path: "a.txt", key: files,
			lister: &treeLister{keys: []string{"x/y/uploads/" + id2738 + "/manifest.partial.json.gz", files}},
			held:   "x/y/uploads/" + id2738 + "/manifest.partial.json.gz", listed: true},
		{name: "spelled x/./y", prefix: "x/./y", read: "x/./y", path: "a.txt", key: files,
			lister: &treeLister{keys: []string{"x/y/uploads/" + id2738 + "/manifest.json.gz"}},
			held:   "x/y/uploads/" + id2738 + "/manifest.json.gz", listed: true},
		{name: "where a writer before #1012 stored its manifest", prefix: "x//y", read: "x//y", path: "a.txt", key: files,
			lister: &treeLister{keys: []string{"x/y//uploads/" + id2738 + "/manifest.json"}},
			held:   "x/y//uploads/" + id2738 + "/manifest.json", listed: true},
		{name: "where a release before v0.44.0 stored s3://b//x/y's", prefix: "x//y", read: "x//y", path: "a.txt",
			key:    files,
			lister: &treeLister{keys: []string{"/x/y/uploads/" + id2738 + "/manifest.json.gz"}},
			held:   "/x/y/uploads/" + id2738 + "/manifest.json.gz", listed: true},
		{name: "a source file named like a manifest, v0.31.0 to v0.43.x", prefix: "x//y", read: "x//y",
			path: "a.txt", key: "x/y/uploads/" + id2738 + "/a.txt",
			lister: &treeLister{keys: []string{"x/y/uploads/" + id2738 + "/a.txt", "x/y/uploads/" + id2738 + "/manifest.json"}},
			held:   "x/y/uploads/" + id2738 + "/manifest.json", listed: true},
		{name: "a real upload before #2052", prefix: "x//y", read: "x//y", path: "a.txt", key: files,
			lister: &treeLister{keys: []string{files}}, listed: true},
		{name: "a source file named manifest.txt, v0.31.0 to v0.43.x", prefix: "x//y", read: "x//y", path: "a.txt",
			key:    "x/y/uploads/" + id2738 + "/a.txt",
			lister: &treeLister{keys: []string{"x/y/uploads/" + id2738 + "/a.txt", "x/y/uploads/" + id2738 + "/manifest.txt"}},
			listed: true},
		{name: "a manifest under the root's files", prefix: "x//y", read: "x//y", path: "a.txt", key: files,
			lister: &treeLister{keys: []string{files, "x/y/uploads/" + id2738 + "/files/manifest.json.gz"}}, listed: true},
		{name: "another upload stored at x/y", prefix: "x//y", read: "x//y", path: "a.txt", key: files,
			lister: &treeLister{keys: []string{files, "x/y/uploads/20261222-00000000000027a9/manifest.json.gz"}}, listed: true},
		{name: "a listing S3 denies reads it as v0.54.0 did", prefix: "x//y", read: "x//y", path: "a.txt", key: files,
			lister: &treeLister{err: denied}, listed: true},
		{name: "read from x/y, as a copy of the dataset there is", prefix: "x//y", read: "x/y", path: "a.txt", key: files,
			lister: &treeLister{keys: []string{"x/y/uploads/" + id2738 + "/manifest.json.gz"}}},
		{name: "read from another prefix", prefix: "x//y", read: "z", path: "a.txt", key: files,
			lister: &treeLister{keys: []string{"x/y/uploads/" + id2738 + "/manifest.json.gz"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := ownCleaned2738(tc.prefix, tc.path, tc.key)
			markOwnCleanedRoots(context.Background(), tc.lister, nil, "b", tc.read, m)
			assert.Equal(t, tc.listed, tc.lister.requests > 0, "listed: %d requests", tc.lister.requests)
			k := NewObjectKeys(m, tc.read)
			got := k.Key(tc.key)
			err := k.CompactedRootErr(got)
			if tc.held == "" {
				assert.NoError(t, err)
				if tc.read == tc.prefix {
					assert.Equal(t, tc.key, got, "read where the upload stored it")
				}
				return
			}
			assert.Equal(t, tc.prefix+"/"+tc.key, got, "read under the prefix as typed, where nothing was stored")
			assert.False(t, k.InCleanedPrefix(got))
			var held *cleanedRootHeldError
			require.True(t, errors.As(err, &held), "refused, with why: %v", err)
			assert.Contains(t, err.Error(), "an upload's manifest is stored at s3://b/"+tc.held)
			assert.Contains(t, err.Error(), "under s3://b/x/y/uploads/"+id2738+"/")
			assert.Contains(t, err.Error(), "No flag makes cargoship read them from this version")
		})
	}
}

// TestMarkOwnCleanedRoots_ARootedManifest pins #2738 for a manifest that
// records "/x//y", as a release before v0.44.0 recorded an upload to
// s3://b//x//y, and stored its direct files at /x/y/uploads/<id>/…, read from
// x//y (#2143): its files are read there, or at the key without the slash,
// unless an upload stored at x/y with its ID owns that root.
func TestMarkOwnCleanedRoots_ARootedManifest(t *testing.T) {
	const key = "/x/y/uploads/" + id2738 + "/a.txt"
	for _, tc := range []struct {
		name string
		keys []string
		held bool
	}{
		{name: "a root that holds no manifest", keys: []string{key}},
		{name: "an upload stored at x/y with the ID", keys: []string{"x/y/uploads/" + id2738 + "/manifest.json.gz"}, held: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := ownCleaned2738("/x//y", "a.txt", key)
			markOwnCleanedRoots(context.Background(), &treeLister{keys: tc.keys}, nil, "b", "x//y", m)
			k := NewObjectKeys(m, "x//y")
			got := k.Key(key)
			err := k.CompactedRootErr(got)
			if !tc.held {
				assert.NoError(t, err)
				assert.Equal(t, key, got, "read as stored, rooted")
				return
			}
			assert.NotContains(t, []string{key, key[1:]}, got)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "under s3://b//x/y/uploads/"+id2738+"/")
			for _, alt := range k.Alternates(got) {
				assert.NotContains(t, []string{key, key[1:]}, alt, "nor where the upload stored it, by another spelling")
			}
		})
	}
}

// TestMarkOwnCleanedRoots_AChainKeepsTheRefusal pins that a version whose
// read refused its own files, as one planted under x//y claiming an upload
// stored at x/y is, keeps that refusal in a chain's merged view, which every
// version built on it reads through (MergeChain).
func TestMarkOwnCleanedRoots_AChainKeepsTheRefusal(t *testing.T) {
	const key = "x/y/uploads/" + id2738 + "/files/a.txt"
	planted := ownCleaned2738("x//y", "a.txt", key)
	markOwnCleanedRoots(context.Background(), &treeLister{keys: []string{"x/y/uploads/" + id2738 + "/manifest.json.gz"}},
		nil, "b", "x//y", planted)
	head := &Manifest{Version: ManifestVersion, UploadID: "20261222-00000000000027b0", DatasetID: id2738, Bucket: "b",
		Prefix: "x//y", SourcePath: "/src", PreviousManifestID: id2738, SyncType: SyncTypeIncremental,
		Files: []FileEntry{{Path: "/src/b.txt", S3Key: "x//y/uploads/20261222-00000000000027b0/files/b.txt", Size: 1}}}
	view := MergeChain([]*Manifest{head, planted})
	k := NewObjectKeys(view, "x//y")
	got := k.Key(key)
	assert.Equal(t, "x//y/"+key, got)
	assert.True(t, errors.As(k.CompactedRootErr(got), new(*cleanedRootHeldError)))
}

// TestMarkOwnCleanedRoots_ACopyOfTheUploadThereIsItsOwn pins #2778 review,
// 1: a manifest in the root that records the version's upload ID and names
// each of its files there at the same key, size and checksum refuses
// nothing, as a copy of the tree from x//y to x/y stores it. Any other does.
func TestMarkOwnCleanedRoots_ACopyOfTheUploadThereIsItsOwn(t *testing.T) {
	const key = "x/y/uploads/" + id2738 + "/files/a.txt"
	const at = "x/y/uploads/" + id2738 + "/manifest.json.gz"
	for _, tc := range []struct {
		name    string
		at      string
		copy    func(*Manifest)
		refused bool
	}{
		{name: "a copy", at: at, copy: func(*Manifest) {}},
		{name: "another size", at: at, copy: func(h *Manifest) { h.Files[0].Size++ }, refused: true},
		{name: "another checksum", at: at, copy: func(h *Manifest) { h.Files[0].Checksum = "beef" }, refused: true},
		{name: "another key", at: at, copy: func(h *Manifest) { h.Files[0].S3Key += "x" }, refused: true},
		{name: "another ID", at: at, copy: func(h *Manifest) { h.UploadID = "20261222-00000000000027a9" }, refused: true},
		{name: "a partial manifest", at: "x/y/uploads/" + id2738 + "/manifest.partial.json.gz", copy: func(*Manifest) {}, refused: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := ownCleaned2738("x//y", "a.txt", key)
			h := ownCleaned2738("x//y", "a.txt", key)
			tc.copy(h)
			read := func(k string) (*Manifest, error) {
				if k != at {
					return nil, errors.New("not a final manifest")
				}
				return h, nil
			}
			markOwnCleanedRoots(context.Background(), &treeLister{keys: []string{tc.at, key}}, read, "b", "x//y", m)
			assert.Equal(t, tc.refused, m.Files[0].ancestorErr != nil, "%v", m.Files[0].ancestorErr)
		})
	}
}

// TestMarkOwnCleanedRoots_AListingThatFailsIsTheReadsError pins #2778
// review, 3: only S3's refusal of the listing reads the files unchecked, as
// v0.54.0 read them. Any other failure refuses them, naming it.
func TestMarkOwnCleanedRoots_AListingThatFailsIsTheReadsError(t *testing.T) {
	const files = "x/y/uploads/" + id2738 + "/files/a.txt"
	for _, tc := range []struct {
		name    string
		err     error
		refused bool
	}{
		{name: "denied", err: &smithy.GenericAPIError{Code: "AccessDenied", Message: "denied"}},
		{name: "a 503", err: &smithy.GenericAPIError{Code: "SlowDown", Message: "slow down"}, refused: true},
		{name: "cancelled", err: context.Canceled, refused: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := ownCleaned2738("x//y", "a.txt", files)
			markOwnCleanedRoots(context.Background(), &treeLister{err: tc.err}, nil, "b", "x//y", m)
			k := NewObjectKeys(m, "x//y")
			err := k.CompactedRootErr(k.Key(files))
			if !tc.refused {
				assert.NoError(t, err)
				assert.Equal(t, files, k.Key(files), "read where the upload stored it")
				return
			}
			require.True(t, IsCleanedRootUnchecked(err), "refused, with why: %v", err)
			assert.ErrorIs(t, err, tc.err)
			assert.Contains(t, err.Error(), "list s3://b/x/y/uploads/")
			assert.False(t, IsCleanedRootHeld(err))
		})
	}
}
