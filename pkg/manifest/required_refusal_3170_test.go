package manifest

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/floor"
)

// required3170 is a direct upload's manifest as this release's writer
// writes it: a file stored, with the ETag S3 gave its PUT and its mode, and
// a duplicate of it, with its mode and no object of its own.
func required3170() *Manifest {
	mode := uint32(0o644)
	return &Manifest{Version: ManifestVersion, UploadID: "20270102-3170required0001", Bucket: "b", Prefix: "p",
		SourcePath: "/src", CreatedAt: time.Date(2027, 1, 2, 0, 0, 0, 0, time.UTC), TotalFiles: 2,
		ChecksumAlgorithm: ChecksumAlgorithmSHA256,
		Files: []FileEntry{
			{Path: "/src/a.txt", Size: 1, S3Key: "uploads/20270102-3170required0001/files/a.txt", ObjectETag: `"e"`,
				Mode: &mode},
			{Path: "/src/b.txt", Size: 1, S3Key: "uploads/20270102-3170required0001/files/a.txt", IsDuplicate: true,
				Mode: &mode},
		}}
}

// edited3170 is m as ToJSON writes it, with edit applied to its document.
func edited3170(t *testing.T, m *Manifest, edit func(doc map[string]any)) []byte {
	t.Helper()
	data, err := m.ToJSON()
	require.NoError(t, err)
	var doc map[string]any
	require.NoError(t, json.Unmarshal(data, &doc))
	edit(doc)
	out, err := json.Marshal(doc)
	require.NoError(t, err)
	return out
}

// file3170 is the i-th entry of doc's files.
func file3170(doc map[string]any, i int) map[string]any {
	return doc["files"].([]any)[i].(map[string]any)
}

// TestFromJSON_RefusesAManifestThatLacksAKeyItsWriterRecords pins #3170,
// part 1: a manifest, final or partial, that lacks a key every manifest this
// release writes records is refused by every read (FromJSON), naming the
// upload and the key, with the way on once. Before, each absence was read as
// a release before v0.58.0 meant it: no track_deletes as a version that says
// nothing of deletes, no object_etag as a direct file a resume judges by its
// size, no mode as a file restored 0644, and a compaction with no
// newest_created_at as one a release before v0.55.0 stored, counted from its
// CreatedAt. A key the writer leaves out by design is no refusal: a chunked
// file's object_etag, and a duplicate's, which has no object of its own.
func TestFromJSON_RefusesAManifestThatLacksAKeyItsWriterRecords(t *testing.T) {
	for _, tc := range []struct {
		name    string
		m       func() *Manifest
		edit    func(doc map[string]any)
		refused string // what the refusal says the manifest records; "" for none
	}{
		{name: "as written", m: required3170, edit: func(map[string]any) {}},
		{name: "no track_deletes", m: required3170, edit: func(doc map[string]any) { delete(doc, "track_deletes") },
			refused: "records no track_deletes"},
		{name: "track_deletes null", m: required3170, edit: func(doc map[string]any) { doc["track_deletes"] = nil },
			refused: "records no track_deletes"},
		{name: "a direct file stored with no object_etag", m: required3170,
			edit: func(doc map[string]any) { delete(file3170(doc, 0), "object_etag") }, refused: "records no files[0].object_etag"},
		{name: "a direct file stored with no mode", m: required3170,
			edit: func(doc map[string]any) { delete(file3170(doc, 0), "mode") }, refused: "records no files[0].mode"},
		{name: "a duplicate with no mode", m: required3170,
			edit: func(doc map[string]any) { delete(file3170(doc, 1), "mode") }, refused: "records no files[1].mode"},
		{name: "a file with no path", m: required3170,
			edit: func(doc map[string]any) { delete(file3170(doc, 0), "path") }, refused: "records no files[0].path"},
		{name: "a compaction with no newest_created_at", m: func() *Manifest {
			m := required3170()
			at := m.CreatedAt.Add(time.Hour)
			m.Compaction = &CompactionRecord{CompactedAt: at, CargoshipVersion: "0.58.0", NewestCreatedAt: m.CreatedAt}
			return m
		}, edit: func(doc map[string]any) { delete(doc["compaction"].(map[string]any), "newest_created_at") },
			refused: "records no compaction.newest_created_at"},
		{name: "a duplicate with no object_etag, as written", m: required3170,
			edit: func(doc map[string]any) { delete(file3170(doc, 1), "object_etag") }},
		{name: "a chunked file with no object_etag or mode, as written", m: func() *Manifest {
			m := required3170()
			m.Files = m.Files[:1]
			m.TotalFiles, m.TotalChunks = 1, 1
			m.Files[0].S3Key, m.Files[0].ObjectETag, m.Files[0].Mode = "uploads/20270102-3170required0001/shard-0/chunk-0.tar.zst", "", nil
			m.Chunks = []ChunkEntry{{ID: 0, S3Key: m.Files[0].S3Key}}
			return m
		}, edit: func(map[string]any) {}},
		{name: "a part of a split file", m: required3170,
			edit: func(doc map[string]any) { file3170(doc, 0)["total_parts"] = 2 }, refused: "records files[0] with a total_parts 2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := edited3170(t, tc.m(), tc.edit)
			got, err := FromJSON(data)
			if tc.refused == "" {
				require.NoError(t, err)
				require.NotNil(t, got)
				return
			}
			require.ErrorIs(t, err, ErrIncomplete)
			msg := err.Error()
			assert.Contains(t, msg, "the manifest of upload 20270102-3170required0001 "+tc.refused)
			assert.Equal(t, IncompleteWayOn, floor.WayOn(err), "the way on")
			assert.Equal(t, 1, strings.Count(msg, IncompleteWayOn), "stated once: %s", msg)
		})
	}
}
