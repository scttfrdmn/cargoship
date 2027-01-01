package manifest

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/floor"
)

// TestFromJSON_ANewerFormatThatChangesAFieldNeedsANewerCargoship pins #1849's
// review round 3 (I2). FromJSON decoded a manifest into this build's struct
// before it checked the format version, so a newer major version that
// changes a field's type (the reviewer's probe: "version":"3.0" with files
// as an object) failed as damaged, and sync's refusal advised removing it.
// It needs a newer cargoship, as a newer version that keeps the types does.
// A manifest of this build's format that is truly malformed is still damaged.
// #3166: one a release before v0.58.0 wrote, without the format floor's
// marker, is refused as that, malformed or not.
func TestFromJSON_ANewerFormatThatChangesAFieldNeedsANewerCargoship(t *testing.T) {
	for _, tc := range []struct {
		name, json string
		newer      bool
		below      bool
	}{
		{"the reviewer's probe: a newer major version with files as an object",
			`{"version":"3.0","upload_id":"u","files":{"a.txt":{"size":1}},"chunks":[]}`, true, false},
		{"a newer major version written as a number",
			`{"version":3,"upload_id":"u","files":[],"chunks":[]}`, true, false},
		{"a newer major version that changes the type of required_features",
			`{"version":"3.0","upload_id":"u","required_features":{"frames":2},"files":[]}`, true, false},
		{"an unknown required feature, with a field of another type",
			`{"version":"2.2","upload_id":"u","required_features":["teleport"],"chunks":{"0":"x"}}`, true, false},
		{"this format, with files as an object",
			`{"version":"2.3","upload_id":"u","required_features":["floor-v0.58"],"files":{"a.txt":1}}`, false, false},
		{"no version, with files as an object", `{"upload_id":"u","required_features":["floor-v0.58"],"files":{"a.txt":1}}`,
			false, false},
		{"this major version written as a number", `{"version":2,"upload_id":"u","required_features":["floor-v0.58"],"files":[]}`,
			false, false},
		{"a known required feature, with files as an object",
			`{"version":"2.3","upload_id":"u","required_features":["frames","floor-v0.58"],"files":{"a.txt":1}}`, false, false},
		{"required_features of another type, in this format",
			`{"version":"2.3","upload_id":"u","required_features":"frames"}`, false, false},
		{"a truncated manifest that says it is a newer version", `{"version":"3.0","upload_id":"u","files":[`, false, false},
		{"not JSON", `manifest`, false, false},
		{"a release before v0.58.0's, with files as an object", `{"version":"2.2","upload_id":"u","files":{"a.txt":1}}`,
			false, true},
		{"a release before v0.58.0's, with no version", `{"upload_id":"u","files":{"a.txt":1}}`, false, true},
		{"a release before v0.58.0's, with a known required feature",
			`{"version":"2.3","upload_id":"u","required_features":["frames"],"files":{"a.txt":1}}`, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := FromJSON([]byte(tc.json))
			require.Error(t, err)
			if tc.newer {
				assert.True(t, errors.Is(err, ErrNeedsNewerCargoship), "it needs a newer cargoship: %v", err)
				return
			}
			if tc.below {
				assert.True(t, errors.Is(err, floor.ErrBelow), "%v", err)
				assert.Equal(t, floor.ManifestRefusal("manifest").Error(), err.Error())
				return
			}
			assert.False(t, errors.Is(err, ErrNeedsNewerCargoship), "it is damaged: %v", err)
			assert.False(t, errors.Is(err, floor.ErrBelow), "it is damaged: %v", err)
			assert.ErrorContains(t, err, "failed to unmarshal JSON")
		})
	}
}
