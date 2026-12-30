package manifest

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestBuilder_SetNotBefore pins #3053's second item: a writer records on a
// full version the time a read by date counts the version it replaced from
// (not_before), only when that is later than the version's own time, and
// never lowers it. A resumed version keeps it.
func TestBuilder_SetNotBefore(t *testing.T) {
	b, err := NewBuilder("u", "/s", "b", "p", "r")
	require.NoError(t, err)
	created := b.Build().CreatedAt
	b.SetNotBefore(created.Add(-time.Hour))
	assert.True(t, b.Build().NotBefore.IsZero(), "not when earlier than its own time")
	b.SetNotBefore(created)
	assert.True(t, b.Build().NotBefore.IsZero(), "nor when the same")
	later := created.Add(48 * time.Hour)
	b.SetNotBefore(later)
	assert.True(t, b.Build().NotBefore.Equal(later), "when later")
	assert.Equal(t, time.UTC, b.Build().NotBefore.Location())
	b.SetNotBefore(created.Add(24 * time.Hour))
	assert.True(t, b.Build().NotBefore.Equal(later), "never lowered")
	assert.True(t, b.Build().NewestCreatedAt().Equal(later), "a read counts it from then")

	resumed, err := NewBuilderFromExisting(b.Build())
	require.NoError(t, err)
	assert.True(t, resumed.Build().NotBefore.Equal(later), "a resumed version keeps it")
}
