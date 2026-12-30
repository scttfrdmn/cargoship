package manifest

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/s3/types"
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

// TestLineTime pins the time a writer records as a full version's
// not_before (#3053): the newest time of the version it replaced and of the
// versions that one continues, through a full version to the one it
// replaced, as EffectiveTimes counts it over the versions stored.
func TestLineTime(t *testing.T) {
	day := func(s string) time.Time {
		t.Helper()
		v, err := time.Parse(time.RFC3339, s)
		require.NoError(t, err)
		return v
	}
	v1 := &Manifest{UploadID: "v1", CreatedAt: day("2026-03-12T00:00:00Z")}
	v2 := &Manifest{UploadID: "v2", ReplacesManifestID: "v1", CreatedAt: day("2000-01-01T00:00:00Z")}
	v3 := &Manifest{UploadID: "v3", PreviousManifestID: "v2", CreatedAt: day("2000-01-02T00:00:00Z"),
		NotBefore: day("2000-01-03T00:00:00Z")}
	stored := map[string]*Manifest{"v1": v1, "v2": v2, "v3": v3}
	reads := 0
	fetch := func(_ context.Context, id string) (*Manifest, error) {
		reads++
		if m, ok := stored[id]; ok {
			return m, nil
		}
		return nil, &types.NoSuchKey{}
	}
	at, err := LineTime(context.Background(), v3, fetch)
	require.NoError(t, err)
	assert.Equal(t, day("2026-03-12T00:00:00Z"), at, "v1's, through v2, the full version that replaced it")
	assert.Equal(t, 2, reads)
	assert.Equal(t, EffectiveTimes([]*Manifest{v1, v2, v3})(v3), at, "as a read counts it")

	delete(stored, "v1")
	at, err = LineTime(context.Background(), v3, fetch)
	require.NoError(t, err, "a version not stored ends the line, as it does for a read")
	assert.Equal(t, day("2000-01-03T00:00:00Z"), at, "v3's not_before")

	boom := errors.New("access denied")
	at, err = LineTime(context.Background(), v3, func(context.Context, string) (*Manifest, error) { return nil, boom })
	require.ErrorIs(t, err, boom)
	assert.Contains(t, err.Error(), "read upload v2, a version upload v3 continues")
	assert.Equal(t, day("2000-01-03T00:00:00Z"), at, "the time of the versions read, a lower bound")

	// The #3089 review, round 4: a refused read where a release before
	// v0.44.0 stored a version unwraps to the not-found of the current
	// location, though the version may be stored there: the lower bound.
	refused := &RootedReadRefusedError{NotFound: fmt.Errorf("failed to download manifest from S3: %w",
		&types.NoSuchKey{}), Bucket: "b", Prefix: "p", UploadID: "v2", Err: boom}
	at, err = LineTime(context.Background(), v3, func(context.Context, string) (*Manifest, error) { return nil, refused })
	require.ErrorAs(t, err, new(*RootedReadRefusedError), "not taken for a version not stored")
	assert.Equal(t, day("2000-01-03T00:00:00Z"), at, "the time of the versions read, a lower bound")

	v1.ReplacesManifestID, stored["v1"] = "v3", v1 // a loop, which a read counts once
	at, err = LineTime(context.Background(), v3, fetch)
	require.NoError(t, err)
	assert.Equal(t, day("2026-03-12T00:00:00Z"), at)
}
