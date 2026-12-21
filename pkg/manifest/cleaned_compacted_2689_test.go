package manifest

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// compacted2689 returns the version a prune before v0.52.0 compacted under
// x//y: upload v2 of the dataset whose root is v1, a full version with no
// parent, naming the root's data.bin where the direct uploader before #2052
// stored it, under x/y, and its own notes.txt under x/y too.
func compacted2689() *Manifest {
	return &Manifest{Version: "2.2", UploadID: "v2", DatasetID: "v1", Bucket: "b", Prefix: "x//y", SourcePath: "/src",
		Files: []FileEntry{
			{Path: "/src/data.bin", S3Key: "x/y/uploads/v1/files/data.bin"},
			{Path: "/src/notes.txt", S3Key: "x/y/uploads/v2/files/notes.txt"},
		}}
}

// TestCompactedAncestorKey pins which entries #2689 reads where the root
// stored them: an entry of a full version of a dataset whose root is
// another upload, with no parent, whose key is the root's in the cleaned
// prefix. A key in another upload's root, one in the prefix as typed, and an
// entry of a version with a parent, of a root, or of a prefix path.Join
// leaves, aren't.
func TestCompactedAncestorKey(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(m *Manifest)
		want bool
	}{
		{name: "the root's file", want: true},
		{name: "a version with a parent", edit: func(m *Manifest) { m.PreviousManifestID = "v1" }},
		{name: "the dataset's root", edit: func(m *Manifest) { m.UploadID, m.DatasetID = "v1", "v1" }},
		{name: "no dataset", edit: func(m *Manifest) { m.DatasetID = "" }},
		{name: "another upload's root", edit: func(m *Manifest) { m.Files[0].S3Key = "x/y/uploads/v9/files/data.bin" }},
		{name: "in the prefix as typed", edit: func(m *Manifest) { m.Files[0].S3Key = "x//y/uploads/v1/files/data.bin" }},
		{name: "another file's path", edit: func(m *Manifest) { m.Files[0].Path = "/src/other.bin" }},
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
			assert.Equal(t, tc.want, compactedAncestorKey(m, &m.Files[0]))
		})
	}
}

// TestMarkCompactedAncestors pins #2689's binding. A compacted version's
// entry of its root's file is read where the root stored it, in the cleaned
// prefix x/y, only while no upload's manifest is stored under x/y's
// uploads/ tree, at the current location or the one before #1012. A dataset
// stored there could have pruned the root a manifest planted under x//y
// claims. A LIST that fails leaves the entry read under x//y, as every other
// key is. Nothing is listed for a manifest with no such entry.
func TestMarkCompactedAncestors(t *testing.T) {
	const ancestor, typed = "x/y/uploads/v1/files/data.bin", "x//y/x/y/uploads/v1/files/data.bin"
	for _, tc := range []struct {
		name   string
		keys   []string
		marked bool
	}{
		{name: "nothing stored at x/y", marked: true},
		{name: "only the pruned root's files at x/y", keys: []string{ancestor, "x/y/uploads/v2/files/notes.txt"}, marked: true},
		{name: "a file named like a manifest at x/y", keys: []string{"x/y/uploads/v1/files/manifest.json.gz"}, marked: true},
		{name: "a dataset stored at x/y", keys: []string{ancestor, "x/y/uploads/v7/" + ManifestFileNameGZ}},
		{name: "a partial manifest at x/y", keys: []string{"x/y/uploads/v7/" + PartialManifestFileNameGZ}},
		{name: "a dataset stored at x/y before #1012", keys: []string{"x/y//uploads/v7/" + ManifestFileName}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := compacted2689()
			l := &pagedLister{keys: tc.keys}
			markCompactedAncestors(context.Background(), l, "b", m)
			assert.Equal(t, tc.marked, m.Files[0].ancestorKey)
			assert.False(t, m.Files[1].ancestorKey, "the version's own file is no root's")
			k := NewObjectKeys(m, "x//y")
			if tc.marked {
				assert.Equal(t, ancestor, k.Key(ancestor))
				assert.True(t, k.InCleanedPrefix(ancestor), "under #2088 review H1's binding")
				assert.Empty(t, UnrecordableCleanedKeys(m), "a compaction of the dataset records the same root")
				return
			}
			assert.Equal(t, typed, k.Key(ancestor))
			assert.False(t, k.InCleanedPrefix(typed))
		})
	}

	t.Run("a LIST that fails", func(t *testing.T) {
		m := compacted2689()
		markCompactedAncestors(context.Background(), &rootedLister{err: errors.New("denied")}, "b", m)
		assert.False(t, m.Files[0].ancestorKey)
		assert.Equal(t, typed, NewObjectKeys(m, "x//y").Key(ancestor))
	})

	t.Run("no entry to read there", func(t *testing.T) {
		m := compacted2689()
		m.PreviousManifestID = "v1"
		l := &pagedLister{}
		markCompactedAncestors(context.Background(), l, "b", m)
		assert.False(t, m.Files[0].ancestorKey)
		assert.Zero(t, l.requests, "nothing is listed")
	})
}

// TestCleanedPrefixHoldsUpload pins the listing behind #2689's binding: the
// upload roots directly under the prefix's uploads/ tree, and under its tree
// from before #1012, each checked for a manifest object as
// StoredUploads.Holding checks a root, page after page. A LIST that fails is
// an error, not a prefix that holds none.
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
		{name: "another prefix's", keys: []string{"x/z/uploads/c/" + ManifestFileNameGZ, "x//y/uploads/c/" + ManifestFileNameGZ}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			held, err := cleanedPrefixHoldsUpload(ctx, &pagedLister{keys: tc.keys}, "b", "x/y")
			require.NoError(t, err)
			assert.Equal(t, tc.want, held)
		})
	}

	denied := errors.New("denied")
	_, err := cleanedPrefixHoldsUpload(ctx, &rootedLister{err: denied}, "b", "x/y")
	require.ErrorIs(t, err, denied)

	// The roots are listed, then the check of one of them fails.
	_, err = cleanedPrefixHoldsUpload(ctx, &failingRootLister{pagedLister: pagedLister{keys: []string{"x/y/uploads/a/files/f"}},
		err: denied}, "b", "x/y")
	require.ErrorIs(t, err, denied)
}

// failingRootLister is pagedLister, failing with err each LIST of a root's
// manifest objects (StoredUploads.Holding).
type failingRootLister struct {
	pagedLister
	err error
}

func (l *failingRootLister) ListObjectsV2(ctx context.Context, in *s3.ListObjectsV2Input,
	opts ...func(*s3.Options)) (*s3.ListObjectsV2Output, error) {
	if strings.HasSuffix(aws.ToString(in.Prefix), "/"+manifestNamePrefix) {
		return nil, l.err
	}
	return l.pagedLister.ListObjectsV2(ctx, in, opts...)
}

// TestUnrecordableCleanedKeys_ACompactedVersionsRoot pins #2689 in what a
// compaction may record: a compacted version's entry of its root's file,
// read where the root stored it, is recordable while the version written
// records that root, and isn't once it records another, or none.
func TestUnrecordableCleanedKeys_ACompactedVersionsRoot(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(m *Manifest)
		want []string
	}{
		{name: "the same root"},
		{name: "another root", edit: func(m *Manifest) { m.DatasetID = "v9" }, want: []string{"/src/data.bin"}},
		{name: "its own root", edit: func(m *Manifest) { m.DatasetID = m.UploadID }, want: []string{"/src/data.bin"}},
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
