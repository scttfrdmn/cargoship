package manifest

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestEntryOwners_ACompactionIsToldByItsRecord pins the review of #2665,
// round 6, finding 1: a compaction records itself (Manifest.Compaction), so
// one whose merged entries are all in a layout EntryOwners doesn't
// recognize is one whose entries are no upload's it can tell, with no
// backup to find. #3170: the backup prune keeps beside it is no longer
// looked for (NoteCompactionBackup is gone). A compaction a release before
// v0.55.0 stored, which records none, is refused by the format floor, as
// every manifest a release before v0.58.0 wrote is (#3166), so a manifest
// that records no compaction is taken for wholly its own.
func TestEntryOwners_ACompactionIsToldByItsRecord(t *testing.T) {
	legacyUpload := func() *Manifest {
		m := chunkedVersion("v2", "", 2, "/s/a", "/s/b")
		unattributedKeys(m, "v2")
		return m
	}
	ownsLegacy := func(t *testing.T, m *Manifest) bool {
		t.Helper()
		owners := NewEntryOwners(m)
		var own, other int
		for _, c := range m.Chunks {
			if !strings.HasPrefix(c.S3Key, "legacy/") {
				continue
			}
			if owners.Own(c.S3Key) {
				own++
			} else {
				other++
			}
		}
		require.Positive(t, own+other, "the test needs a chunk in a layout EntryOwners doesn't recognize")
		require.True(t, own == 0 || other == 0, "one answer for every such chunk")
		return own > 0
	}

	t.Run("it records its compaction: taken for one that may list another upload's entries", func(t *testing.T) {
		m := legacyUpload()
		at := time.Now().UTC()
		m.Compaction = &CompactionRecord{CompactedAt: at, CargoshipVersion: "0.58.0", NewestCreatedAt: at}
		data, err := m.ToJSON()
		require.NoError(t, err)
		m, err = FromJSON(data)
		require.NoError(t, err)
		require.NotNil(t, m.Compaction, "it survives a write and a read")
		assert.False(t, ownsLegacy(t, m))
		n, _ := UnattributedEntries(m)
		assert.Equal(t, 4, n, "two chunks and two files")
	})

	t.Run("no record: wholly its own", func(t *testing.T) {
		m := legacyUpload()
		assert.True(t, ownsLegacy(t, m))
		n, _ := UnattributedEntries(m)
		assert.Zero(t, n)
	})
}
