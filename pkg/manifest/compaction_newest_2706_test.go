package manifest

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestCompactionRecord_NewestCreatedAt pins #2706: a compaction keeps its
// version's own CreatedAt, and has no ancestors, so a read by date (dataset
// --as-of) counted it from that alone; after a writer's clock stepped back,
// it was taken for a date before a change it merged. It records the newest
// CreatedAt of the versions it merged, and NewestCreatedAt is the later of
// that and its own. It needs no required feature, and the schema takes it.
// #3170: every compaction records it, and a reader refuses one that doesn't,
// as a compaction a release before v0.55.0 stored.
func TestCompactionRecord_NewestCreatedAt(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 15, 0, 0, 0, time.UTC)
	m := chunkedVersion("v3", "", 1, "/s/a")
	m.CreatedAt = t0
	assert.Equal(t, t0, m.NewestCreatedAt(), "not a compaction")
	m.Compaction = &CompactionRecord{CompactedAt: t0, CargoshipVersion: "0.55.0"}
	assert.Equal(t, t0, m.NewestCreatedAt(), "none recorded")
	m.Compaction.NewestCreatedAt = t0.Add(-time.Hour)
	assert.Equal(t, t0, m.NewestCreatedAt(), "an older one: its own")
	m.Compaction.NewestCreatedAt = t0.Add(5 * time.Hour)
	assert.Equal(t, t0.Add(5*time.Hour), m.NewestCreatedAt())

	data, err := m.ToJSON()
	require.NoError(t, err)
	var doc struct {
		Compaction map[string]json.RawMessage `json:"compaction"`
	}
	require.NoError(t, json.Unmarshal(data, &doc))
	assert.JSONEq(t, `"2026-12-01T20:00:00Z"`, string(doc.Compaction["newest_created_at"]))
	got, err := FromJSON(data)
	require.NoError(t, err)
	require.NotNil(t, got.Compaction)
	assert.True(t, got.Compaction.NewestCreatedAt.Equal(t0.Add(5*time.Hour)), "it survives a write and a read")
	assert.Equal(t, []string{FormatFeatureFloor}, got.RequiredFeatures, "no reader must know it: the floor's marker alone (#3166)")
	violations, err := ValidateAgainstSchema(data)
	require.NoError(t, err)
	for _, v := range violations {
		assert.NotContains(t, v, "compaction", "the schema takes it")
	}

	delete(doc.Compaction, "newest_created_at")
	var whole map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(data, &whole))
	whole["compaction"], err = json.Marshal(doc.Compaction)
	require.NoError(t, err)
	data, err = json.Marshal(whole)
	require.NoError(t, err)
	_, err = FromJSON(data)
	require.ErrorIs(t, err, ErrIncomplete)
	assert.Contains(t, err.Error(), "records no compaction.newest_created_at")
}
