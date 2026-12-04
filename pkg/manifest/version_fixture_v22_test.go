package manifest

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestVersionFixture_V22RoundTrip pins #1256: the format then current, 2.2,
// had no committed fixture, so nothing proved a real 2.2 manifest keeps
// parsing and round-trips. v2.2.json is a manifest written by v0.46.0 (the
// second version of a `sync` chain, chunked with a frame index), with the host
// name, bucket, prefix and paths replaced. Parsing it, writing it back and
// parsing that again must lose nothing, and both forms must satisfy the schema.
// Writing it back adds the required_features its frames call for (#1504).
func TestVersionFixture_V22RoundTrip(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("testdata", "manifests", "v2.2.json"))
	require.NoError(t, err)

	m, err := FromJSON(data)
	require.NoError(t, err)
	assert.Equal(t, "2.2", m.Version)
	assert.Empty(t, m.RequiredFeatures, "2.2 has no required_features")

	// 2.2's dataset versioning, and 2.1's frames, survive the parse.
	assert.Equal(t, "20261201-42dfe6bb", m.DatasetID)
	assert.Equal(t, 2, m.VersionOrdinal)
	assert.Equal(t, "20261201-42dfe6bb", m.PreviousManifestID)
	assert.Equal(t, SyncTypeIncremental, m.SyncType)
	assert.ElementsMatch(t, []string{FormatFeatureVersioning, FormatFeatureFrames}, m.FormatFeatures)
	require.Len(t, m.Files, 1)
	require.Len(t, m.Chunks, 1)
	assert.Len(t, m.Chunks[0].Frames, 2)
	assert.NotEmpty(t, m.Files[0].Checksum)
	assert.NotEmpty(t, m.Files[0].ContentHash)
	assert.Positive(t, m.Files[0].ArchiveOffset)

	out, err := m.ToJSON()
	require.NoError(t, err)
	violations, err := ValidateAgainstSchema(out)
	require.NoError(t, err)
	assert.Empty(t, violations, "the re-serialized manifest must satisfy the schema: %v", violations)

	again, err := FromJSON(out)
	require.NoError(t, err)
	want := *m
	want.RequiredFeatures = []string{FormatFeatureFrames}
	assert.Equal(t, &want, again, "a parse and re-serialize must be lossless")
}
