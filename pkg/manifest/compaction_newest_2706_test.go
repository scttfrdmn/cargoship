package manifest

import (
	"encoding/json"
	"strings"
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
// that and its own. The field is additive: omitted when zero, as on a
// compaction an earlier release stored, with no required feature, and in
// the schema.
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

	m.Compaction.NewestCreatedAt = time.Time{}
	data, err = m.ToJSON()
	require.NoError(t, err)
	assert.False(t, strings.Contains(string(data), "newest_created_at"), "omitted when none is recorded")
	got, err = FromJSON(data)
	require.NoError(t, err)
	assert.Equal(t, t0, got.NewestCreatedAt())
}
