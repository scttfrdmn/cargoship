package manifest

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestVersionFixture_CurrentRoundTrip pins #1256 for the format this release
// writes: v2.3-floor.json is v2.2.json, a manifest written by v0.46.0 (the
// second version of a `sync` chain, chunked with a frame index, with the
// host name, bucket, prefix and paths replaced), as this release writes it:
// format 2.3, with the required_features its frames call for (#1504) and the
// format floor's marker (#3166). Parsing it, writing it back and parsing
// that again must lose nothing, and both forms must satisfy the schema.
// v2.2.json itself is refused (TestVersionFixturesParseAndValidate).
func TestVersionFixture_CurrentRoundTrip(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("testdata", "manifests", "v2.3-floor.json"))
	require.NoError(t, err)

	m, err := FromJSON(data)
	require.NoError(t, err)
	assert.Equal(t, ManifestVersion, m.Version)
	assert.Equal(t, []string{FormatFeatureFrames, FormatFeatureFloor}, m.RequiredFeatures)

	// 2.2's dataset versioning, and 2.1's frames, survive the parse.
	assert.Equal(t, "20261201-42dfe6bb", m.DatasetID)
	assert.Equal(t, 2, m.VersionOrdinal)
	assert.Equal(t, "20261201-42dfe6bb", m.PreviousManifestID)
	assert.Equal(t, SyncTypeIncremental, m.SyncType)
	assert.ElementsMatch(t, []string{FormatFeatureVersioning, FormatFeatureFrames, FormatFeatureFloor}, m.FormatFeatures)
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
	assert.Equal(t, m, again, "a parse and re-serialize must be lossless")
}
