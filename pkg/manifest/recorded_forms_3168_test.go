package manifest

import (
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/floor"
)

// recorded3168 is a manifest of this release's forms: at prefix p, upload
// id3168, a chunk at its key under the prefix and one relative to it, a file
// in each, and a direct file, as a compacted version's merged files are.
func recorded3168() *Manifest {
	const id = id3168
	return &Manifest{Version: ManifestVersion, UploadID: id, PreviousManifestID: "20261201-0000000000000001",
		Bucket: "b", Prefix: "p", SourcePath: "/src",
		Chunks: []ChunkEntry{{S3Key: "p/uploads/" + id + "/shard-0/chunk-0.tar.zst"},
			{S3Key: "uploads/" + id + "/shard-1/chunk-00001.tar.zst"}},
		Shards: []ShardEntry{{ChunkKeys: []string{"uploads/" + id + "/shard-0/chunk-0.tar.zst"}}},
		Files: []FileEntry{
			{Path: "/src/a.txt", S3Key: "p/uploads/" + id + "/shard-0/chunk-0.tar.zst", Size: 1},
			{Path: "/src/b.txt", S3Key: "uploads/" + id + "/shard-1/chunk-00001.tar.zst", Size: 1},
			{Path: "/src/c.txt", S3Key: "p/uploads/" + id + "/files/c.txt", Size: 1},
			{Path: "/src/d.txt", S3Key: "p/uploads/20261201-0000000000000001/files/d.txt",
				OriginalS3Key: "p/uploads/20261201-0000000000000001/files/d.txt", Size: 1},
		}}
}

const id3168 = "20261202-3168a1b2c3d4e5f6"

// TestFromJSON_RefusesARecordedFormNoReleaseSinceWrites pins #3168 D1, with
// #3240's DF-2 and DF-12. A manifest that carries the format floor's marker
// but records its prefix, an upload ID or an object key in a form no
// release since v0.58.0 writes is refused by FromJSON, once, for every
// reader, as the floor refuses what a release before v0.58.0 wrote: each
// form is one a release before it wrote, or one something other than
// CargoShip did, which the readers no longer interpret. The refusal names
// the field and its value, and gives no way on of its own: the release that
// wrote the form refuses the marker.
func TestFromJSON_RefusesARecordedFormNoReleaseSinceWrites(t *testing.T) {
	const id = id3168
	chunk := func(k string) func(*Manifest) {
		return func(m *Manifest) { m.Chunks[0].S3Key, m.Files[0].S3Key = k, k }
	}
	file := func(k string) func(*Manifest) { return func(m *Manifest) { m.Files[2].S3Key = k } }
	for _, tc := range []struct {
		name, want string
		mutate     func(*Manifest)
	}{
		{"a prefix with a trailing slash (DF-2)", `prefix "p/"`, func(m *Manifest) { m.Prefix = "p/" }},
		{"a prefix with a leading slash", `prefix "/p"`, func(m *Manifest) { m.Prefix = "/p" }},
		{"a prefix with an empty segment", `prefix "x//p"`, func(m *Manifest) { m.Prefix = "x//p" }},
		{"a prefix with a . segment", `prefix "x/./p"`, func(m *Manifest) { m.Prefix = "x/./p" }},
		{"a prefix with a .. segment", `prefix "x/../p"`, func(m *Manifest) { m.Prefix = "x/../p" }},
		{"a direct upload under x//y, its files under the prefix cleaned, as before v0.52.0", `prefix "x//y"`,
			func(m *Manifest) { m.Prefix, m.Chunks, m.Shards, m.Files = "x//y", nil, nil, m.Files[2:3] }},
		{"no upload ID", `upload_id ""`, func(m *Manifest) { m.UploadID = "" }},
		{"an upload ID of two segments (DF-12)", `upload_id "A/B"`, func(m *Manifest) { m.UploadID = "A/B" }},
		{"an upload ID of ..", `upload_id ".."`, func(m *Manifest) { m.UploadID = ".." }},
		{"an upload ID with a backslash", `upload_id "a\\b"`, func(m *Manifest) { m.UploadID = `a\b` }},
		{"a previous manifest ID of two segments (DF-12)", `previous_manifest_id "A/B"`,
			func(m *Manifest) { m.PreviousManifestID = "A/B" }},
		{"a previous manifest ID of .", `previous_manifest_id "."`, func(m *Manifest) { m.PreviousManifestID = "." }},
		{"a chunk key as an s3:// URL", "chunks[0].s3_key", chunk("s3://b/p/uploads/" + id + "/shard-0/chunk-0.tar.zst")},
		{"a chunk key as an https:// URL", "chunks[0].s3_key",
			chunk("https://b.s3.us-west-2.amazonaws.com/p/uploads/" + id + "/shard-0/chunk-0.tar.zst")},
		{"a chunk key qualified with the bucket", "chunks[0].s3_key", chunk("b/p/uploads/" + id + "/shard-0/chunk-0.tar.zst")},
		{"a chunk key with a leading slash", "chunks[0].s3_key", chunk("/p/uploads/" + id + "/shard-0/chunk-0.tar.zst")},
		{"a relative chunk key with a leading slash", "chunks[0].s3_key", chunk("/uploads/" + id + "/shard-0/chunk-0.tar.zst")},
		{"a chunk under an uploads/uploads/ root, as before #1637", "chunks[0].s3_key",
			chunk("p/uploads/uploads/" + id + "/shard-0/chunk-0.tar.zst")},
		{"a chunk key under another prefix", "chunks[0].s3_key", chunk("q/uploads/" + id + "/shard-0/chunk-0.tar.zst")},
		{"a chunk key whose upload ID is ..", "chunks[0].s3_key", chunk("uploads/../shard-0/chunk-0.tar.zst")},
		{"a shard's chunk key as a URL", "shards[0].chunk_keys[0]",
			func(m *Manifest) { m.Shards[0].ChunkKeys[0] = "s3://b/p/uploads/" + id + "/shard-0/chunk-0.tar.zst" }},
		{"a direct file at the prefix's root, as before v0.31.0", "files[2].s3_key", file("p/c.txt")},
		{"a direct file in its upload's root, as v0.31.0 to v0.43.x stored it", "files[2].s3_key",
			file("p/uploads/" + id + "/c.txt")},
		{"a direct file under another prefix", "files[2].s3_key", file("q/uploads/" + id + "/files/c.txt")},
		{"a direct file with no path", "files[2].s3_key", file("p/uploads/" + id + "/files/")},
		{"a direct file of an upload ID of two segments", "files[2].s3_key", file("p/uploads/A/B/files/c.txt")},
		{"a direct file's key as a URL", "files[2].s3_key", file("s3://b/p/uploads/" + id + "/files/c.txt")},
		{"an original key as a URL", "files[3].original_s3_key",
			func(m *Manifest) { m.Files[3].OriginalS3Key = "s3://b/" + m.Files[3].S3Key }},
		{"a file key that is neither", "files[2].s3_key", file("k1")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := recorded3168()
			tc.mutate(m)
			data, err := m.ToJSON()
			require.NoError(t, err)
			_, err = FromJSON(data)
			require.Error(t, err, "a form no release since v0.58.0 records was read")
			assert.True(t, floor.Refused(err), "refused as the floor refuses: %v", err)
			assert.True(t, errors.Is(err, floor.ErrBelow), "%v", err)
			assert.False(t, errors.Is(err, floor.ErrNewer), "%v", err)
			assert.False(t, errors.Is(err, ErrNeedsNewerCargoship), "%v", err)
			assert.Empty(t, floor.WayOn(err), "no way on of its own")
			assert.Contains(t, err.Error(), tc.want)
			assert.Contains(t, err.Error(), "#3168")
			assert.False(t, strings.Contains(err.Error(), "\n"), "one line: %q", err)
		})
	}

	t.Run("this release's forms", func(t *testing.T) {
		data, err := recorded3168().ToJSON()
		require.NoError(t, err)
		_, err = FromJSON(data)
		require.NoError(t, err, "chunk keys relative and under the prefix, and direct files, a compacted "+
			"version's merged ones of another upload among them")
	})
	t.Run("at the bucket root", func(t *testing.T) {
		m := recorded3168()
		m.Prefix = ""
		m.Chunks[0].S3Key, m.Files[0].S3Key = "uploads/"+id+"/shard-0/chunk-0.tar.zst", "uploads/"+id+"/shard-0/chunk-0.tar.zst"
		m.Files[2].S3Key = "uploads/" + id + "/files/c.txt"
		m.Files[3].S3Key, m.Files[3].OriginalS3Key = "uploads/"+id+"/files/d.txt", ""
		data, err := m.ToJSON()
		require.NoError(t, err)
		_, err = FromJSON(data)
		require.NoError(t, err)
	})
	t.Run("a version copied from another prefix, read where it records", func(t *testing.T) {
		// #2151: a copy records the prefix it was written under, and keys
		// its objects there; it is read as recorded, and --allow-relocated
		// re-roots its keys where it is read (NewObjectKeys).
		m := recorded3168()
		m.Prefix = "x"
		for i := range m.Chunks {
			m.Chunks[i].S3Key = strings.Replace(m.Chunks[i].S3Key, "p/", "x/", 1)
		}
		for i := range m.Files {
			m.Files[i].S3Key = strings.Replace(m.Files[i].S3Key, "p/", "x/", 1)
			m.Files[i].OriginalS3Key = strings.Replace(m.Files[i].OriginalS3Key, "p/", "x/", 1)
		}
		data, err := m.ToJSON()
		require.NoError(t, err)
		got, err := FromJSON(data)
		require.NoError(t, err)
		assert.Equal(t, "y/uploads/"+id+"/files/c.txt", NewObjectKeys(got, "y").Key(got.Files[2].S3Key),
			"read where it was copied to")
	})
}
