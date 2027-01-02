package manifest

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/floor"
)

// TestVersionFixturesParseAndValidate is the version-compatibility guard (#274):
// the committed fixture of the manifest this release writes must keep parsing
// via FromJSON AND satisfy the embedded schema, so a change to the structs or
// schema can't silently orphan what this release wrote.
//
// v2.3-floor.json is v2.3.json as this release writes it, with the format
// floor's marker, floor-v0.58, in both feature lists (#3166). v2.3.json is a
// 2.3 manifest as v0.51.0 to v0.57.x wrote one, v2.2.json a real manifest a
// released binary wrote (#1256), and v2.1 and v2.0 older ones still: since
// v0.58.0 each is refused, with the one message, and kept as the guard of that.
func TestVersionFixturesParseAndValidate(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("testdata", "manifests", "v2.3-floor.json"))
	require.NoError(t, err, "fixture must exist")
	m, err := FromJSON(data)
	require.NoError(t, err, "v2.3-floor.json must parse via FromJSON")
	assert.Equal(t, ManifestVersion, m.Version)
	assert.NotEmpty(t, m.Files, "parsed manifest should retain files")
	assert.NotEmpty(t, m.Chunks, "parsed manifest should retain chunks")
	violations, err := ValidateAgainstSchema(data)
	require.NoError(t, err)
	assert.Empty(t, violations, "v2.3-floor.json must satisfy the schema; violations: %v", violations)

	for _, file := range []string{"v2.3.json", "v2.2.json", "v2.1.json", "v2.0.json"} {
		t.Run(file, func(t *testing.T) {
			data, err := os.ReadFile(filepath.Join("testdata", "manifests", file))
			require.NoError(t, err, "fixture must exist")
			m, err := FromJSON(data)
			assert.Nil(t, m)
			require.True(t, errors.Is(err, floor.ErrBelow), "%s: %v", file, err)
			assert.Equal(t, floor.ManifestRefusal("manifest").Error(), err.Error())
		})
	}
}

// TestVersionFixture_RoundTripReserialize confirms a parsed fixture re-serializes
// to schema-valid JSON (a parse that silently dropped required data would fail
// re-validation).
func TestVersionFixture_RoundTripReserialize(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("testdata", "manifests", "v2.3-floor.json"))
	require.NoError(t, err)

	m, err := FromJSON(data)
	require.NoError(t, err)

	reserialized, err := m.ToJSON()
	require.NoError(t, err)

	violations, err := ValidateAgainstSchema(reserialized)
	require.NoError(t, err)
	assert.Empty(t, violations, "re-serialized manifest must satisfy the schema: %v", violations)
}
