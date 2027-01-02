package manifest

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

// compactedAs makes m what dataset prune's compaction stores of a version
// (asCompaction): a full version that builds on nothing, of a dataset, at
// the ordinal of the version it compacted, that records its compaction
// (Compaction; #3170: no longer told by the backup prune keeps beside it).
func compactedAs(m *Manifest) *Manifest {
	at := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	m.Compaction = &CompactionRecord{CompactedAt: at, CargoshipVersion: "0.58.0", NewestCreatedAt: at}
	m.PreviousManifestID, m.SyncType = "", SyncTypeFull
	if m.DatasetID == "" {
		m.DatasetID = "d"
	}
	if m.VersionOrdinal < 2 {
		m.VersionOrdinal = 2
	}
	return m
}

// TestEntryOwners_AManifestNoMergeWroteOwnsItsEntries pins the review of
// #2665, round 3, finding 2. An entry whose key names no upload under the
// manifest's prefix was taken to be no upload's, so a balance refused every
// manifest with one, and its --dry-run too, with no flag past it: one
// whose chunks a release keyed in a layout EntryOwners doesn't recognize,
// though no other upload's entry can be in it. Only a merge of a chain, as
// dataset prune compacts one, lists another upload's entries. A manifest that
// isn't compacted and lists none of them is wholly its own upload's.
func TestEntryOwners_AManifestNoMergeWroteOwnsItsEntries(t *testing.T) {
	legacy := func(m *Manifest) *Manifest {
		unattributedKeys(m, m.UploadID)
		return m
	}
	datasetFirst := func(m *Manifest) *Manifest {
		m.DatasetID, m.VersionOrdinal = m.UploadID, 1
		return m
	}
	withEntryOf := func(m *Manifest, id string) *Manifest {
		key := "uploads/" + id + "/shard-0/chunk-0.tar.zst"
		m.Files = append(m.Files, FileEntry{Path: "/s/old", Size: 10, ShardID: 0, S3Key: key, ObjectETag: "e", Mode: new(uint32(0o644))})
		m.Chunks = append(m.Chunks, ChunkEntry{ID: 0, ShardID: 0, S3Key: key, FileCount: 1, UncompressedSize: 10,
			CompressedSize: 5})
		return m
	}
	withEntryOfLegacy := func(m *Manifest, id string) *Manifest {
		key := "legacy/" + id + "/shard-0/chunk-0.tar.zst"
		m.Files = append(m.Files, FileEntry{Path: "/s/old", Size: 10, ShardID: 0, S3Key: key, ObjectETag: "e", Mode: new(uint32(0o644))})
		m.Chunks = append(m.Chunks, ChunkEntry{ID: 0, ShardID: 0, S3Key: key, FileCount: 1, UncompressedSize: 10,
			CompressedSize: 5})
		return m
	}
	// The review of #2665, round 4, finding 2: what a compaction records of
	// its version, a full version of a dataset past its first, a full
	// version a sync stores in place of an incremental one records too.
	fullVersion := func(m *Manifest) *Manifest {
		m.DatasetID, m.VersionOrdinal, m.SyncType, m.ReplacesManifestID = "d", 3, SyncTypeFull, "v2"
		return m
	}
	noOrdinal := func(m *Manifest) *Manifest {
		m.DatasetID = m.UploadID // a dataset, and no ordinal: unknown, not compacted
		return m
	}
	// The review of #2665, round 4, finding 3: a file's key qualified with
	// the bucket, as an uploader before v0.16.0 recorded one, beside its
	// chunk's key: one object.
	bucketQualified := func(m *Manifest) *Manifest {
		for i := range m.Files {
			m.Files[i].S3Key = m.Bucket + "/" + m.Prefix + "/" + m.Files[i].S3Key
		}
		return m
	}
	withDirectFile := func(m *Manifest) *Manifest {
		// A direct file a release before v0.31.0 stored at <prefix>/<name>.
		m.Files = append(m.Files, FileEntry{Path: "/s/notes.txt", Size: 10, S3Key: "p/notes.txt", ObjectETag: "e", Mode: new(uint32(0o644))})
		return m
	}
	merged := MergeChain([]*Manifest{legacy(chunkedVersion("v2", "v1", 2, "/s/a", "/s/e")),
		legacy(chunkedVersion("v1", "", 4, "/s/a", "/s/b", "/s/c", "/s/d"))})

	for _, tc := range []struct {
		name string
		m    *Manifest
		own  bool
	}{
		{"an upload before v0.31.0", legacy(chunkedVersion("v1", "", 2, "/s/a", "/s/b", "/s/c")), true},
		{"a dataset's first version", datasetFirst(legacy(chunkedVersion("v1", "", 2, "/s/a", "/s/b"))), true},
		{"a full version a sync stored", fullVersion(legacy(chunkedVersion("v3", "", 2, "/s/a", "/s/b"))), true},
		{"a file keyed with its bucket beside its chunk's key", bucketQualified(legacy(chunkedVersion("v1", "", 2, "/s/a", "/s/b"))),
			true},
		{"a version that records a dataset and no ordinal", noOrdinal(legacy(chunkedVersion("v1", "", 2, "/s/a"))), true},
		// The review of #2665, round 4, finding 5: an incremental version can
		// list a file in its ancestor's chunk.
		{"an incremental version", legacy(chunkedVersion("v2", "v1", 2, "/s/a", "/s/b")), false},
		{"an incremental that lists its ancestor's chunk", withEntryOfLegacy(legacy(chunkedVersion("v2", "v1", 2, "/s/a")), "v1"),
			false},
		{"a version dataset prune compacted", compactedAs(legacy(chunkedVersion("v2", "v1", 2, "/s/a", "/s/b"))), false},
		{"one that lists another upload's entry", withEntryOf(legacy(chunkedVersion("v2", "v1", 2, "/s/a")), "v1"), false},
		{"one with a direct file beside its chunks", withDirectFile(legacy(chunkedVersion("v2", "", 2, "/s/a"))), false},
		{"the merged view of a chain", merged, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			owners := NewEntryOwners(tc.m)
			var legacyKeys int
			for _, f := range tc.m.Files {
				if strings.Contains(f.S3Key, "legacy/") {
					legacyKeys++
					assert.Equal(t, tc.own, owners.Own(f.S3Key), "Own(%q)", f.S3Key)
				}
			}
			for _, c := range tc.m.Chunks {
				if strings.Contains(c.S3Key, "legacy/") {
					legacyKeys++
					assert.Equal(t, tc.own, owners.Own(c.S3Key), "Own(%q)", c.S3Key)
				}
			}
			assert.Positive(t, legacyKeys, "the test needs an entry in a layout EntryOwners doesn't recognize")
			assert.False(t, owners.Own(""), "an entry never stored (#902) is no upload's")

			n, _ := UnattributedEntries(tc.m)
			if tc.own {
				assert.Zero(t, n, "a manifest wholly its own has no entry whose upload can't be told")
			} else {
				assert.GreaterOrEqual(t, n, legacyKeys, "each entry in that layout is one whose upload can't be told")
			}
		})
	}
}
