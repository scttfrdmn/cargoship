package manifest

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestWithMember_KeepsEveryOtherByte pins the patch a stamp stores (#3035
// review, 3): not_before set at the top level of the JSON as stored, every
// other byte kept, a field this release doesn't know included.
func TestWithMember_KeepsEveryOtherByte(t *testing.T) {
	const v = `"2026-03-11T00:30:00Z"`
	for _, tc := range []struct {
		name, in, want, err string
	}{
		{"added after the last member",
			"{\n  \"a\": 1,\n  \"x_later\": {\"kept\": [1, 2.50, \"\\u00e9\"]}\n}",
			"{\n  \"a\": 1,\n  \"x_later\": {\"kept\": [1, 2.50, \"\\u00e9\"]},\n  \"not_before\": " + v + "\n}", ""},
		{"after a number", `{"a": 10}`, "{\"a\": 10,\n  \"not_before\": " + v + "}", ""},
		{"after a literal", "{\"a\": true }", "{\"a\": true,\n  \"not_before\": " + v + " }", ""},
		{"set in place", `{"not_before": "2000-01-01T00:00:00Z", "a": 1}`, `{"not_before": ` + v + `, "a": 1}`, ""},
		{"set in place, of another type", `{"a": 1, "not_before" : null}`, `{"a": 1, "not_before" : ` + v + `}`, ""},
		{"in an empty object", "{}", "{\n  \"not_before\": " + v + "\n}", ""},
		{"a nested member of the name is left", `{"x": {"not_before": 1}}`,
			"{\"x\": {\"not_before\": 1},\n  \"not_before\": " + v + "}", ""},
		{"a name held twice", `{"not_before": 1, "a": 2, "not_before": 3}`, "", `holds "not_before" twice`},
		{"not an object", `[1]`, "", "isn't a JSON object"},
		{"not JSON", `{"a": }`, "", "invalid character"},
		{"something after the object", `{} {}`, "", "something follows"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := withMember([]byte(tc.in), "not_before", []byte(v))
			if tc.err != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, string(got))
		})
	}
}

// TestWithMember_AStoredManifest: a manifest as ToJSON encodes it, patched,
// reads as itself with NotBefore set.
func TestWithMember_AStoredManifest(t *testing.T) {
	m := &Manifest{Version: "2.3", UploadID: "u", Prefix: "p", Bucket: "b"}
	data, err := m.ToJSON()
	require.NoError(t, err)
	got, err := withMember(data, "not_before", []byte(`"2026-03-11T00:30:00Z"`))
	require.NoError(t, err)
	back, err := FromJSON(got)
	require.NoError(t, err)
	assert.Equal(t, "2026-03-11T00:30:00Z", back.NotBefore.UTC().Format("2006-01-02T15:04:05Z07:00"))
	back.NotBefore = m.NotBefore
	again, err := back.ToJSON()
	require.NoError(t, err)
	assert.Equal(t, string(data), string(again))
}
