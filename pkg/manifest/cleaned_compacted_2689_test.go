package manifest

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// compacted2689 returns the version a prune before v0.52.0 compacted under
// x//y: upload v2 of the dataset whose root is v1, a full version with no
// parent, naming the root's data.bin where the direct uploader before #2052
// stored it, under x/y, and its own notes.txt under x/y too, each with the
// SHA-256 of its bytes (body2689).
func compacted2689() *Manifest {
	return &Manifest{Version: "2.2", UploadID: "v2", DatasetID: "v1", Bucket: "b", Prefix: "x//y", SourcePath: "/src",
		ChecksumAlgorithm: ChecksumAlgorithmSHA256, Files: []FileEntry{
			fileOf2689("/src/data.bin", "x/y/uploads/v1/files/data.bin"),
			fileOf2689("/src/notes.txt", "x/y/uploads/v2/files/notes.txt"),
		}}
}

// body2689 is the content of the file at path in the manifests of
// compacted2689 and pruned2689.
func body2689(path string) string { return "cargoship-test 2689 " + path + "\n" }

// fileOf2689 is the entry of the file at path, stored at key, with its size
// and the SHA-256 of its content (body2689).
func fileOf2689(path, key string) FileEntry {
	sum := sha256.Sum256([]byte(body2689(path)))
	return FileEntry{Path: path, S3Key: key, Size: int64(len(body2689(path))), Checksum: hex.EncodeToString(sum[:])}
}

// TestCompactedAncestorKey pins which entries #2689 reads where the upload
// that stored them did: an entry of a full version of a dataset whose root
// is another upload, with no parent, whose key is another upload's in the
// cleaned prefix, the root's or, since review round 4, that of a version a
// prune merged between the root and it. One in the version's own root,
// which #2088 review H1 binds, one in the prefix as typed, and an entry of a
// version with a parent, of a root, or of a prefix path.Join leaves, aren't.
func TestCompactedAncestorKey(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(m *Manifest)
		want string // the upload whose root it is in; "" for none
	}{
		{name: "the root's file", want: "v1"},
		{name: "a version with a parent", edit: func(m *Manifest) { m.PreviousManifestID = "v1" }},
		{name: "the dataset's root", edit: func(m *Manifest) { m.UploadID, m.DatasetID = "v1", "v1" }},
		{name: "no dataset", edit: func(m *Manifest) { m.DatasetID = "" }},
		// Review round 4: a version between the root and the one compacted,
		// which the prune merged, as it merged the root.
		{name: "another upload's root", edit: func(m *Manifest) { m.Files[0].S3Key = "x/y/uploads/v9/files/data.bin" }, want: "v9"},
		{name: "another upload's root, keyed as v0.31.0 to v0.43.x did", edit: func(m *Manifest) {
			m.Files[0].S3Key = "x/y/uploads/v9/data.bin"
		}, want: "v9"},
		{name: "the version's own root", edit: func(m *Manifest) { m.Files[0].S3Key = "x/y/uploads/v2/files/data.bin" }},
		{name: "in the prefix as typed", edit: func(m *Manifest) { m.Files[0].S3Key = "x//y/uploads/v1/files/data.bin" }},
		// Review round 7: another file's object, as a --enable-dedup
		// duplicate records it; its SHA-256 binds it.
		{name: "another file's object", edit: func(m *Manifest) { m.Files[0].Path = "/src/other.bin" }, want: "v1"},
		{name: "a prefix path.Join leaves", edit: func(m *Manifest) {
			m.Prefix, m.Files[0].S3Key = "x/y", "x/y/uploads/v1/files/data.bin"
		}},
		{name: "a root ID that isn't a segment", edit: func(m *Manifest) {
			m.DatasetID, m.Files[0].S3Key = "v/1", "x/y/uploads/v/1/files/data.bin"
		}},
		{name: "an upload ID that isn't a segment", edit: func(m *Manifest) { m.UploadID = ".." }},
		{name: "a chunked version", edit: func(m *Manifest) { m.TotalChunks = 1 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := compacted2689()
			if tc.edit != nil {
				tc.edit(m)
			}
			id, ok := compactedAncestorKey(m, &m.Files[0])
			assert.Equal(t, tc.want, id)
			assert.Equal(t, tc.want != "", ok)
		})
	}
}

// TestMarkCompactedAncestors pins #2689's binding. A compacted version's
// entry of its root's file is read where the root stored it, in the cleaned
// prefix x/y, unless an upload's manifest is stored under x/y's uploads/
// tree, at the current location or the one before #1012. A dataset stored
// there could have pruned the root a manifest planted under x//y claims.
// Every such file is one delete, prune and lifecycle keep (#2689 review, 3).
// A LIST that fails marks it too, with the listing's error, which restore
// and verify refuse it with (#2689 review, 2). Nothing is listed for a
// manifest with no such entry, nor under a prefix path.Join leaves.
func TestMarkCompactedAncestors(t *testing.T) {
	const ancestor, typed = "x/y/uploads/v1/files/data.bin", "x//y/x/y/uploads/v1/files/data.bin"
	for _, tc := range []struct {
		name   string
		keys   []string
		marked bool
		// held is the manifest that shows a dataset at x/y, when one does.
		held string
	}{
		{name: "nothing stored at x/y", marked: true},
		{name: "only the pruned root's files at x/y", keys: []string{ancestor, "x/y/uploads/v2/files/notes.txt"}, marked: true},
		{name: "a file named like a manifest at x/y", keys: []string{"x/y/uploads/v1/files/manifest.json.gz"}, marked: true},
		{name: "a dataset stored at x/y", keys: []string{ancestor, "x/y/uploads/v7/" + ManifestFileNameGZ},
			held: "x/y/uploads/v7/" + ManifestFileNameGZ},
		{name: "a partial manifest at x/y", keys: []string{"x/y/uploads/v7/" + PartialManifestFileNameGZ},
			held: "x/y/uploads/v7/" + PartialManifestFileNameGZ},
		{name: "a dataset stored at x/y before #1012", keys: []string{"x/y//uploads/v7/" + ManifestFileName},
			held: "x/y//uploads/v7/" + ManifestFileName},
		// Review round 3: at s3://b//x/y, as a release before v0.44.0 stored
		// it, and its sync to s3://b//x/y/, with a chunk a balance since
		// v0.44.0 wrote without the slash.
		{name: "a dataset stored at s3://b//x/y before v0.44.0", keys: []string{"/x/y/uploads/v1/" + ManifestFileNameGZ,
			"x/y/uploads/v1/shard-0/chunk-rebalance-9.tar.zst"}, held: "/x/y/uploads/v1/" + ManifestFileNameGZ},
		{name: "a sync to s3://b//x/y/ before v0.44.0", keys: []string{"/x/y//uploads/v7/" + ManifestFileName},
			held: "/x/y//uploads/v7/" + ManifestFileName},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := compacted2689()
			markCompactedAncestors(context.Background(), &treeLister{keys: tc.keys}, "b", m.Prefix, m)
			assert.Equal(t, tc.marked, m.Files[0].ancestorKey)
			assert.False(t, m.Files[1].ancestorKey, "the version's own file is no root's")
			k := NewObjectKeys(m, "x//y")
			if tc.marked {
				require.NoError(t, m.Files[0].ancestorErr)
				assert.Equal(t, ancestor, k.Key(ancestor))
				assert.True(t, k.InCleanedPrefix(ancestor), "under #2088 review H1's binding")
				assert.True(t, k.CompactedRootFile(ancestor))
				assert.True(t, k.OwnObjectInCleanedPrefix(ancestor), "kept by delete, prune and lifecycle")
				require.NoError(t, k.CompactedRootErr(ancestor))
				assert.Empty(t, UnrecordableCleanedKeys(m), "a compaction of the dataset records the same root")
				return
			}
			assert.Equal(t, typed, k.Key(ancestor))
			assert.False(t, k.InCleanedPrefix(typed))
			assert.False(t, k.CompactedRootFile(typed))
			// Review round 10, 2: and the readers refuse it, naming the
			// manifest. It was read there without a word, where nothing
			// was stored: a bare 404.
			err := k.CompactedRootErr(typed)
			require.Error(t, err, "read under the prefix as typed without a word")
			for _, want := range []string{"the files of upload v1 that version v2 names, under s3://b/x/y/uploads/v1/",
				"an upload's manifest is stored at s3://b/" + tc.held, "a dataset stored at the prefix x/y may own them",
				"Restore the version's other files by path"} {
				assert.Contains(t, err.Error(), want)
			}
			require.NoError(t, k.CompactedRootErr(ancestor), "no reader reaches the root's key")
			require.NoError(t, k.CompactedRootErr("x/y/uploads/v2/files/notes.txt"), "the version's own file")
		})
	}

	// Review round 2: it isn't read where the root stored it, by any reader,
	// whether the reader asks CompactedRootErr or not. It was, and download,
	// shell and restore jobs download, which don't ask, read it there.
	t.Run("a LIST that fails", func(t *testing.T) {
		denied := errors.New("AccessDenied")
		m := compacted2689()
		markCompactedAncestors(context.Background(), &treeLister{err: denied}, "b", m.Prefix, m)
		require.False(t, m.Files[0].ancestorKey)
		k := NewObjectKeys(m, "x//y")
		assert.Equal(t, typed, k.Key(ancestor), "under the prefix as typed, where nothing was stored")
		assert.False(t, k.InCleanedPrefix(typed))
		assert.False(t, k.CompactedRootFile(typed))
		require.NoError(t, k.CompactedRootErr(ancestor), "no reader reaches the root's key")
		err := k.CompactedRootErr(typed)
		require.ErrorIs(t, err, denied)
		for _, want := range []string{"the files of upload v1 that version v2 names, under s3://b/x/y/uploads/v1/",
			"list s3://b/x/y/uploads/: AccessDenied", "no dataset is stored at x/y, nor at /x/y",
			"s3:ListBucket on s3://b for the prefixes x/y/uploads/, x/y//uploads/, /x/y/uploads/ and /x/y//uploads/"} {
			assert.Contains(t, err.Error(), want)
		}
		require.NoError(t, k.CompactedRootErr("x/y/uploads/v2/files/notes.txt"), "the version's own file")
	})

	// Review round 3: so does the LIST of /x/y/uploads/, where a release
	// before v0.44.0 stored a dataset at s3://b//x/y, after those of x/y's
	// own trees found nothing.
	t.Run("a LIST of the rooted tree that fails", func(t *testing.T) {
		denied := errors.New("AccessDenied")
		m := compacted2689()
		l := &treeLister{err: denied, failAt: 3}
		markCompactedAncestors(context.Background(), l, "b", m.Prefix, m)
		require.False(t, m.Files[0].ancestorKey)
		assert.Equal(t, 3, l.requests)
		err := NewObjectKeys(m, "x//y").CompactedRootErr(typed)
		require.ErrorIs(t, err, denied)
		assert.Contains(t, err.Error(), "list s3://b//x/y/uploads/: AccessDenied")
	})

	for _, tc := range []struct {
		name string
		edit func(m *Manifest)
	}{
		{name: "a version with a parent", edit: func(m *Manifest) { m.PreviousManifestID = "v1" }},
		{name: "a prefix path.Join leaves", edit: func(m *Manifest) {
			m.Prefix, m.Files[0].S3Key = "x/y", "x/y/uploads/v1/files/data.bin"
		}},
		{name: "the root's file under the prefix as typed", edit: func(m *Manifest) {
			m.Files[0].S3Key = "x//y/uploads/v1/files/data.bin"
		}},
	} {
		t.Run("nothing listed for "+tc.name, func(t *testing.T) {
			m := compacted2689()
			tc.edit(m)
			l := &treeLister{}
			markCompactedAncestors(context.Background(), l, "b", m.Prefix, m)
			assert.False(t, m.Files[0].ancestorKey)
			assert.Zero(t, l.requests, "nothing is listed")
		})
	}
}

// TestMarkCompactedAncestors_ARelocatedRead pins #2689 review round 9, 2: a
// version read from another prefix than it records is a copy, whose keys
// ObjectKeys.Key reads under that prefix as typed, the merged files' among
// them. Its read listed the uploads/ trees of the prefix it records, as
// path.Join cleaned it, which it reads nothing in, so a role allowed
// s3:ListBucket on the prefix it reads alone was refused the files. Nothing
// is listed now, and they are read under the prefix read.
func TestMarkCompactedAncestors_ARelocatedRead(t *testing.T) {
	const ancestor = "x/y/uploads/v1/files/data.bin"
	for _, read := range []string{"z//w", "z/w", "/z//w/", "x/z"} {
		t.Run(read, func(t *testing.T) {
			m := compacted2689()
			l := &treeLister{err: errors.New("AccessDenied")}
			markCompactedAncestors(context.Background(), l, "b", read, m)
			assert.Zero(t, l.requests, "listed outside the prefix read")
			require.NoError(t, m.Files[0].ancestorErr)
			require.True(t, m.Files[0].ancestorKey)
			assert.False(t, m.Files[1].ancestorKey, "the version's own file is no root's")
			k := NewObjectKeys(m, read)
			want := strings.Trim(read, "/") + "/uploads/v1/files/data.bin"
			assert.Equal(t, want, k.Key(ancestor))
			require.NoError(t, k.CompactedRootErr(want))
		})
	}

	// The prefix it records, with its slashes, isn't another prefix, nor
	// (review round 10, 3) is one that cleans to the same path: a read from
	// x/y reads the marked files in the tree the listing checks. Compared as
	// typed, it was taken for another prefix, marked them unlisted, and read
	// them where a dataset stored at x/y may own them.
	for _, read := range []string{"x//y/", "/x//y", "x/y", "/x/y/", "x/./y"} {
		t.Run("read from "+read, func(t *testing.T) {
			m := compacted2689()
			l := &treeLister{}
			markCompactedAncestors(context.Background(), l, "b", read, m)
			assert.Positive(t, l.requests, "the trees of x/y aren't listed")
			assert.True(t, m.Files[0].ancestorKey, "no dataset at x/y")

			m = compacted2689()
			l = &treeLister{keys: []string{"x/y/uploads/v7/" + ManifestFileNameGZ}}
			markCompactedAncestors(context.Background(), l, "b", read, m)
			assert.False(t, m.Files[0].ancestorKey, "marked a file a dataset stored at x/y may own")
			var held *compactedRootHeldError
			require.ErrorAs(t, m.Files[0].ancestorErr, &held)
			assert.Equal(t, "x/y/uploads/v7/"+ManifestFileNameGZ, held.manifest)
		})
	}
}

// TestMarkCompactedAncestors_ACopyAtTheCleanedPrefix pins #2689 review round
// 11. A copy of the dataset at x//y to x/y, read there, is listed (review
// round 10, 3), and the listing found the copy's own manifests, the version
// read's or one of its chain's, as another dataset's: every merged file was
// refused. Those are skipped, where the chain is read from; a manifest of
// any other upload, or the chain's stored anywhere else, still counts.
func TestMarkCompactedAncestors_ACopyAtTheCleanedPrefix(t *testing.T) {
	const own, head, other = "x/y/uploads/v2/" + ManifestFileNameGZ, "x/y/uploads/v3/" + ManifestFileNameGZ,
		"x/y/uploads/v7/" + ManifestFileNameGZ
	for _, tc := range []struct {
		name, from string
		// chained is whether v2 is read as ResolveChain reads it for v3,
		// built on it, and not alone.
		chained bool
		keys    []string
		held    string
	}{
		{name: "the copy's own manifests", from: "x/y", chained: true,
			keys: []string{own, head, "x/y/uploads/v1/files/data.bin", own + ".pre-compact.bak"}},
		{name: "the copy's, stored before #1012", from: "/x/y/", chained: true,
			keys: []string{"x/y//uploads/v2/" + ManifestFileName, "x/y//uploads/v3/" + ManifestFileName}},
		{name: "the compacted version's own, read alone", from: "x/y", keys: []string{own}},
		{name: "another dataset's beside the copy's", from: "x/y", chained: true, keys: []string{own, head, other},
			held: other},
		// The newer version of the copy is outside the chain the
		// compacted version is read in, alone, and counts.
		{name: "a newer version than the compacted one, read alone", from: "x/y", keys: []string{own, head},
			held: head},
		{name: "the chain's under /x/y, where it isn't read from", from: "x/y", chained: true,
			keys: []string{"/x/y/uploads/v2/" + ManifestFileNameGZ}, held: "/x/y/uploads/v2/" + ManifestFileNameGZ},
		// Read from a prefix that cleans to x/y, the chain is read from
		// none of its trees, so a manifest there is another dataset's
		// whatever upload ID it is of, as a planted manifest claims any.
		{name: "read from x//y", from: "x//y", chained: true, keys: []string{own, head}, held: own},
		{name: "read from x/./y", from: "x/./y", chained: true, keys: []string{head}, held: head},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := compacted2689()
			if !tc.chained {
				markCompactedAncestors(context.Background(), &treeLister{keys: tc.keys}, "b", tc.from, m)
			} else {
				v3 := &Manifest{UploadID: "v3", DatasetID: "v1", PreviousManifestID: "v2"}
				_, err := ResolveChain(context.Background(), v3, func(ctx context.Context, id string) (*Manifest, error) {
					markCompactedAncestors(ctx, &treeLister{keys: tc.keys}, "b", tc.from, m)
					return m, nil
				})
				require.NoError(t, err)
			}
			if tc.held == "" {
				require.NoError(t, m.Files[0].ancestorErr)
				assert.True(t, m.Files[0].ancestorKey, "refused a merged file of the copy")
				return
			}
			assert.False(t, m.Files[0].ancestorKey, "marked a file a dataset stored at x/y may own")
			var held *compactedRootHeldError
			require.ErrorAs(t, m.Files[0].ancestorErr, &held)
			assert.Equal(t, tc.held, held.manifest)
		})
	}

	// ResolveChain gives each fetch the IDs of the versions it read before.
	v1 := &Manifest{UploadID: "v1", DatasetID: "v1"}
	v2 := &Manifest{UploadID: "v2", DatasetID: "v1", PreviousManifestID: "v1"}
	v3 := &Manifest{UploadID: "v3", DatasetID: "v1", PreviousManifestID: "v2"}
	got := map[string][]string{}
	_, err := ResolveChain(context.Background(), v3, func(ctx context.Context, id string) (*Manifest, error) {
		got[id] = chainRead(ctx)
		return map[string]*Manifest{"v1": v1, "v2": v2}[id], nil
	})
	require.NoError(t, err)
	assert.Equal(t, map[string][]string{"v2": {"v3"}, "v1": {"v3", "v2"}}, got)
	assert.Nil(t, chainRead(context.Background()))
}

// pruned2689 returns the version a prune before v0.52.0 that kept the newest
// of three direct syncs under x//y compacted: upload v3 of the dataset whose
// root is v1, a full version with no parent, naming the root's data.bin,
// the second sync's notes.txt and its own more.txt, each in its own upload's
// root under x/y, where the direct uploader before #2052 stored it (#2689
// review round 4). It is v0.51.1's cleaned-direct-compacted-head fixture's.
func pruned2689() *Manifest {
	return &Manifest{Version: "2.3", UploadID: "v3", DatasetID: "v1", Bucket: "b", Prefix: "x//y", SourcePath: "/src",
		ChecksumAlgorithm: ChecksumAlgorithmSHA256, Files: []FileEntry{
			fileOf2689("/src/data.bin", "x/y/uploads/v1/files/data.bin"),
			fileOf2689("/src/notes.txt", "x/y/uploads/v2/files/notes.txt"),
			fileOf2689("/src/more.txt", "x/y/uploads/v3/files/more.txt"),
		}}
}

// TestMarkCompactedAncestors_EveryVersionThePruneMerged pins #2689 review
// round 4. A prune before v0.52.0 that kept the newest of three syncs
// compacted it, merging the root's data.bin and the second sync's
// notes.txt, each at its own upload's key under x/y, and removed both
// their manifests. Only the root's was read there: the second's was read
// under x//y, where nothing was stored, and restore failed its pre-flight
// HEAD. Both are read there now, kept by delete, prune and lifecycle, and,
// when the listing fails, each refused with an error that names its own
// upload. The version's own more.txt is #2088 review H1's, as before.
func TestMarkCompactedAncestors_EveryVersionThePruneMerged(t *testing.T) {
	merged := map[string]string{"x/y/uploads/v1/files/data.bin": "v1", "x/y/uploads/v2/files/notes.txt": "v2"}
	const own = "x/y/uploads/v3/files/more.txt"

	m := pruned2689()
	l := &treeLister{keys: slices.Concat(slices.Collect(maps.Keys(merged)), []string{own})}
	markCompactedAncestors(context.Background(), l, "b", m.Prefix, m)
	assert.Equal(t, 4, l.requests, "each of the four trees listed once, whatever the uploads merged")
	k := NewObjectKeys(m, "x//y")
	for key := range merged {
		assert.Equal(t, key, k.Key(key), "read where its upload stored it")
		assert.True(t, k.InCleanedPrefix(key), key)
		assert.True(t, k.CompactedRootFile(key), key)
		assert.True(t, k.OwnObjectInCleanedPrefix(key), "%s is kept by delete, prune and lifecycle", key)
		require.NoError(t, k.CompactedRootErr(key))
	}
	assert.Equal(t, own, k.Key(own))
	assert.True(t, k.InCleanedPrefix(own))
	assert.False(t, k.CompactedRootFile(own), "the version's own file is no merged upload's")
	assert.False(t, m.Files[2].ancestorKey)
	assert.Empty(t, UnrecordableCleanedKeys(m), "a compaction of the dataset records the same uploads")

	denied := errors.New("AccessDenied")
	m = pruned2689()
	markCompactedAncestors(context.Background(), &treeLister{err: denied}, "b", m.Prefix, m)
	k = NewObjectKeys(m, "x//y")
	for key, id := range merged {
		typed := "x//y/" + key
		assert.Equal(t, typed, k.Key(key), "under the prefix as typed, where nothing was stored")
		assert.False(t, k.CompactedRootFile(typed))
		err := k.CompactedRootErr(typed)
		require.ErrorIs(t, err, denied)
		assert.Contains(t, err.Error(), "the files of upload "+id+" that version v3 names, under s3://b/x/y/uploads/"+id+"/")
	}
	require.NoError(t, k.CompactedRootErr(own), "the version's own file")
}

// TestCleanedPrefixHoldsUpload pins the listing behind #2689's binding: the
// objects of the prefix's uploads/ tree, and of its tree from before #1012,
// listed for one directly in an upload root with a manifest object's name,
// as StoredUploads.Holding finds one. A LIST that fails is an error, not a
// prefix that holds none, and so is one whose pages don't go on.
func TestCleanedPrefixHoldsUpload(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name string
		keys []string
		want bool
	}{
		{name: "empty"},
		{name: "files only", keys: []string{"x/y/uploads/a/files/f", "x/y/uploads/b/files/g", "x/y/uploads/c/files/h"}},
		{name: "a manifest past other roots", keys: []string{"x/y/uploads/a/files/f", "x/y/uploads/b/files/g",
			"x/y/uploads/c/" + ManifestFileNameGZ}, want: true},
		{name: "an encrypted manifest", keys: []string{"x/y/uploads/c/" + EncryptedManifestFileNameGZ}, want: true},
		{name: "before #1012", keys: []string{"x/y//uploads/c/" + ManifestFileNameGZ}, want: true},
		{name: "at s3://b//x/y before v0.44.0", keys: []string{"x/y/uploads/a/files/f",
			"/x/y/uploads/c/" + ManifestFileNameGZ}, want: true},
		{name: "a sync to s3://b//x/y/ before v0.44.0", keys: []string{"/x/y//uploads/c/" + ManifestFileName}, want: true},
		{name: "names a manifest has, not in a root", keys: []string{"x/y/uploads/" + ManifestFileNameGZ,
			"x/y/uploads/a/files/" + ManifestFileNameGZ, "x/y/uploads/a/manifest.d/" + ManifestFileNameGZ}},
		{name: "another prefix's", keys: []string{"x/z/uploads/c/" + ManifestFileNameGZ, "x//y/uploads/c/" + ManifestFileNameGZ,
			"/x/z/uploads/c/" + ManifestFileNameGZ, "/x//y/uploads/c/" + ManifestFileNameGZ}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, page := range []int{1, 2, 1000} {
				held, err := cleanedPrefixHoldsUpload(ctx, &treeLister{keys: tc.keys, page: page}, "b", "x/y", nil)
				require.NoError(t, err)
				assert.Equal(t, tc.want, held != "", "%d a page", page)
				if held != "" {
					assert.Contains(t, tc.keys, held, "the key of the manifest found")
				}
			}
		})
	}

	denied := errors.New("denied")
	_, err := cleanedPrefixHoldsUpload(ctx, &treeLister{err: denied}, "b", "x/y", nil)
	require.ErrorIs(t, err, denied)
	assert.Contains(t, err.Error(), "list s3://b/x/y/uploads/: denied")

	// A later page fails, or the LIST of a later tree: x/y/uploads/ is two
	// pages, x/y//uploads/ the third request, /x/y/uploads/ the fourth and
	// /x/y//uploads/ the fifth.
	for _, failAt := range []int{2, 3, 4, 5} {
		l := &treeLister{keys: []string{"x/y/uploads/a/files/f", "x/y/uploads/b/files/g"}, page: 1, err: denied, failAt: failAt}
		_, err = cleanedPrefixHoldsUpload(ctx, l, "b", "x/y", nil)
		require.ErrorIs(t, err, denied, "LIST %d", failAt)
	}

	// A page that says more follow and holds nothing.
	_, err = cleanedPrefixHoldsUpload(ctx, &treeLister{keys: []string{"x/y/uploads/a/files/f", "x/y/uploads/b/files/g"},
		page: 1, empty: true}, "b", "x/y", nil)
	require.ErrorContains(t, err, "list s3://b/x/y/uploads/: S3 said more objects follow, but gave none to list on from")
}

// TestCleanedPrefixHoldsUpload_ListsAPageOrTwoOfEachRoot pins #2689 review,
// 1: the uploads/ tree of the cleaned prefix is listed once, not a LIST for
// each root in it, and a root with many objects costs a page or two. It
// listed each root, so a dataset of 5,000 versions cost 5,000 LISTs on each
// read of its compacted version.
func TestCleanedPrefixHoldsUpload_ListsAPageOrTwoOfEachRoot(t *testing.T) {
	ctx := context.Background()
	many := func(root string, n int, name string) []string {
		keys := make([]string, n)
		for i := range keys {
			keys[i] = fmt.Sprintf("x/y/uploads/%s/%s%05d", root, name, i)
		}
		return keys
	}
	var small []string
	for i := range 5000 {
		small = append(small, fmt.Sprintf("x/y/uploads/v%05d/files/data.bin", i))
	}
	big := slices.Concat(many("a", 3000, "files/f"), many("b", 3000, "files/f"), many("c", 3000, "files/f"))
	for _, tc := range []struct {
		name     string
		keys     []string
		want     bool
		requests int
	}{
		// Five pages of x/y/uploads/, and one each of x/y//uploads/,
		// /x/y/uploads/ and /x/y//uploads/ (review round 3); or six of
		// x/y/uploads/, the last its 5,001st object, the manifest; or the
		// five, x/y//uploads/, and /x/y/uploads/, which holds one.
		{name: "5,000 roots of a file each", keys: small, requests: 8},
		{name: "5,000 roots and a dataset's manifest", keys: append(slices.Clone(small),
			"x/y/uploads/v04999/"+ManifestFileNameGZ), want: true, requests: 6},
		{name: "5,000 roots and a manifest stored before v0.44.0", keys: append(slices.Clone(small),
			"/x/y/uploads/v00000/"+ManifestFileNameGZ), want: true, requests: 7},
		// A page of each root's files/, one past the last, and a page of
		// each other tree.
		{name: "3 roots of 3,000 files each", keys: big, requests: 7},
		{name: "a manifest after 3,000 files", keys: append(slices.Clone(big), "x/y/uploads/c/"+ManifestFileNameGZ),
			want: true, requests: 4},
		// Past a root's objects after its manifest objects' names, and past a
		// directory of it named manifest.….
		{name: "past what follows a root's manifest objects", keys: append(many("a", 2500, "shard-0/chunk-"),
			"x/y/uploads/b/"+ManifestFileNameGZ), want: true, requests: 2},
		{name: "past a directory named manifest.…", keys: append(many("a", 2500, "manifest.d/"),
			"x/y/uploads/a/"+ManifestFileNameGZ), want: true, requests: 2},
		{name: "names between manifest and manifest.", keys: append(many("a", 1500, "manifest-"),
			"x/y/uploads/a/"+ManifestFileNameGZ), want: true, requests: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := &treeLister{keys: tc.keys}
			held, err := cleanedPrefixHoldsUpload(ctx, l, "b", "x/y", nil)
			require.NoError(t, err)
			assert.Equal(t, tc.want, held != "")
			assert.Equal(t, tc.requests, l.requests, "LISTs")
			assert.Zero(t, l.delimited, "a root at a time")
		})
	}
}

// treeLister answers a ListObjectsV2 as S3 does: the keys under its Prefix
// after its StartAfter, or its continuation token, sorted, page of them at
// a time (1,000 when 0, or MaxKeys when that is fewer), each page's last
// entry the token to the next. With a delimiter, the keys below one past
// the prefix are one entry, a common prefix. It counts each request, and
// those with a delimiter. err fails each request, or with failAt only that
// one; empty leaves each page that says more follow without a key.
type treeLister struct {
	keys      []string
	page      int
	err       error
	failAt    int
	empty     bool
	requests  int
	delimited int
}

func (l *treeLister) ListObjectsV2(_ context.Context, in *s3.ListObjectsV2Input, _ ...func(*s3.Options)) (*s3.ListObjectsV2Output, error) {
	l.requests++
	if l.err != nil && (l.failAt == 0 || l.failAt == l.requests) {
		return nil, l.err
	}
	prefix, delim := aws.ToString(in.Prefix), aws.ToString(in.Delimiter)
	if delim != "" {
		l.delimited++
	}
	after := aws.ToString(in.StartAfter)
	if in.ContinuationToken != nil {
		after = *in.ContinuationToken
	}
	size := cmp.Or(l.page, 1000)
	if n := int(aws.ToInt32(in.MaxKeys)); n > 0 && n < size {
		size = n
	}
	keys := slices.Clone(l.keys)
	slices.Sort(keys)
	out := &s3.ListObjectsV2Output{IsTruncated: aws.Bool(false)}
	var entries []string
	for _, k := range keys {
		rest, ok := strings.CutPrefix(k, prefix)
		if !ok {
			continue
		}
		if i := strings.Index(rest, delim); delim != "" && i >= 0 {
			k = prefix + rest[:i+len(delim)]
		}
		if k <= after || slices.Contains(entries, k) {
			continue
		}
		if len(entries) == size {
			out.IsTruncated, out.NextContinuationToken = aws.Bool(true), aws.String(entries[size-1])
			break
		}
		entries = append(entries, k)
	}
	for _, k := range entries {
		if delim != "" && strings.HasSuffix(k, delim) && strings.Count(k[len(prefix):], delim) == 1 {
			out.CommonPrefixes = append(out.CommonPrefixes, s3types.CommonPrefix{Prefix: aws.String(k)})
			continue
		}
		out.Contents = append(out.Contents, s3types.Object{Key: aws.String(k)})
	}
	if l.empty && aws.ToBool(out.IsTruncated) {
		out.Contents = nil
	}
	return out, nil
}

// TestUnrecordableCleanedKeys_ACompactedVersionsRoot pins #2689 in what a
// compaction may record: a compacted version's entry of its root's file,
// read where the root stored it, is recordable while the version written is
// a compacted one, which reads it there, and isn't once it is its dataset's
// root. The merged view it is judged in records the chain's parent, which
// the compaction written drops, so a parent doesn't make it unrecordable.
// Review round 4: such a version reads a file of any upload's root there,
// the root's or a merged version's, whatever dataset it records, so another
// dataset ID doesn't either.
func TestUnrecordableCleanedKeys_ACompactedVersionsRoot(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(m *Manifest)
		want []string
	}{
		{name: "the same root"},
		{name: "another root", edit: func(m *Manifest) { m.DatasetID = "v9" }},
		{name: "its own root", edit: func(m *Manifest) { m.DatasetID = m.UploadID }, want: []string{"/src/data.bin"}},
		{name: "a parent, which the compaction drops", edit: func(m *Manifest) { m.PreviousManifestID = "v1" }},
		{name: "no dataset", edit: func(m *Manifest) { m.DatasetID = "" }, want: []string{"/src/data.bin"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := compacted2689()
			m.Files[0].ancestorKey = true
			if tc.edit != nil {
				tc.edit(m)
			}
			assert.Equal(t, tc.want, UnrecordableCleanedKeys(m))
		})
	}
}

// TestSelectiveExtractor_CompactedRootErr pins what a restore's pre-flight
// asks (#2689 review, 2): the listing's error, for a restore of a file of
// the root that its read couldn't check, and nil for one that doesn't
// restore such a file, or whose read could.
func TestSelectiveExtractor_CompactedRootErr(t *testing.T) {
	denied := errors.New("AccessDenied")
	m := compacted2689()
	markCompactedAncestors(context.Background(), &treeLister{err: denied}, "b", m.Prefix, m)
	se := NewSelectiveExtractor(m, nil, 0)
	require.ErrorIs(t, se.CompactedRootErr([]string{"/src/notes.txt", "/src/data.bin"}), denied)
	require.NoError(t, se.CompactedRootErr([]string{"/src/notes.txt"}), "the version's own file")

	m = compacted2689()
	markCompactedAncestors(context.Background(), &treeLister{}, "b", m.Prefix, m)
	require.NoError(t, NewSelectiveExtractor(m, nil, 0).CompactedRootErr([]string{"/src/data.bin"}))
}

// TestNewReadChain_SamplesNoMergedFileItCantRead pins #2689 review round 10,
// 1: a merged file whose read is refused, as the listing that tells whether
// it is the dataset's failed (CompactedRootErr), is no sample of how the
// version's data is stored. verify without --deep HEADed it under the prefix
// as typed, where nothing was stored, and failed the version, "data object
// missing", for a file it reads none of.
func TestNewReadChain_SamplesNoMergedFileItCantRead(t *testing.T) {
	m := compacted2689()
	markCompactedAncestors(context.Background(), &treeLister{err: errors.New("AccessDenied")}, "b", m.Prefix, m)
	k := NewObjectKeys(m, m.Prefix)
	typed := k.Key("x/y/uploads/v1/files/data.bin")
	require.Error(t, k.CompactedRootErr(typed))

	rc := NewReadChain(m.Prefix, []*Manifest{m}, nil)
	require.Len(t, rc.versions, 1)
	assert.NotContains(t, rc.versions[0].own, typed, "sampled a file no read reads")
	assert.Contains(t, rc.versions[0].own, k.Key("x/y/uploads/v2/files/notes.txt"), "the version's own file")
}
