package manifest

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestFromJSON_ANewerFormatThatChangesAFieldNeedsANewerCargoship pins #1849's
// review round 3 (I2). FromJSON decoded a manifest into this build's struct
// before it checked the format version, so a newer major version that
// changes a field's type (the reviewer's probe: "version":"3.0" with files
// as an object) failed as damaged, and sync's refusal advised removing it.
// It needs a newer cargoship, as a newer version that keeps the types does.
// A manifest of this build's format that is truly malformed is still damaged.
func TestFromJSON_ANewerFormatThatChangesAFieldNeedsANewerCargoship(t *testing.T) {
	for _, tc := range []struct {
		name, json string
		newer      bool
	}{
		{"the reviewer's probe: a newer major version with files as an object",
			`{"version":"3.0","upload_id":"u","files":{"a.txt":{"size":1}},"chunks":[]}`, true},
		{"a newer major version written as a number",
			`{"version":3,"upload_id":"u","files":[],"chunks":[]}`, true},
		{"a newer major version that changes the type of required_features",
			`{"version":"3.0","upload_id":"u","required_features":{"frames":2},"files":[]}`, true},
		{"an unknown required feature, with a field of another type",
			`{"version":"2.2","upload_id":"u","required_features":["teleport"],"chunks":{"0":"x"}}`, true},
		{"this format, with files as an object", `{"version":"2.2","upload_id":"u","files":{"a.txt":1}}`, false},
		{"no version, with files as an object", `{"upload_id":"u","files":{"a.txt":1}}`, false},
		{"this major version written as a number", `{"version":2,"upload_id":"u","files":[]}`, false},
		{"a known required feature, with files as an object",
			`{"version":"2.2","upload_id":"u","required_features":["frames"],"files":{"a.txt":1}}`, false},
		{"required_features of another type, in this format",
			`{"version":"2.2","upload_id":"u","required_features":"frames"}`, false},
		{"a truncated manifest that says it is a newer version", `{"version":"3.0","upload_id":"u","files":[`, false},
		{"not JSON", `manifest`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := FromJSON([]byte(tc.json))
			require.Error(t, err)
			if tc.newer {
				assert.True(t, errors.Is(err, ErrNeedsNewerCargoship), "it needs a newer cargoship: %v", err)
				return
			}
			assert.False(t, errors.Is(err, ErrNeedsNewerCargoship), "it is damaged: %v", err)
			assert.ErrorContains(t, err, "failed to unmarshal JSON")
		})
	}
}
