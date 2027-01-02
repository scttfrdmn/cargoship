package manifest

import (
	"bytes"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/floor"
)

// TestAManifestIsCheckedWhateverHoldsIt pins the #3251 review, findings 3
// and 4. FromJSON checks what a manifest records, but a JSON decode of a
// value that held a Manifest, as a field, an element, a map's value or
// through a pointer, filled it with none of those checks: a manifest that
// records a form no release since v0.58.0 writes was read as if one did.
// Manifest's UnmarshalJSON is FromJSON now, so each such decode refuses it,
// as the format floor refuses it, and decodes a well-formed one as FromJSON
// does. JSON's null leaves the Manifest as it was.
func TestAManifestIsCheckedWhateverHoldsIt(t *testing.T) {
	good := recorded3168()
	refused := recorded3168()
	refused.Prefix = "x//p"
	type env struct {
		Manifest Manifest `json:"manifest"`
	}
	type ptrEnv struct {
		Manifest *Manifest `json:"manifest"`
	}
	decodes := []struct {
		name   string
		decode func(m []byte) (*Manifest, error)
	}{
		{"a *Manifest", func(m []byte) (*Manifest, error) {
			var got Manifest
			return &got, json.Unmarshal(m, &got)
		}},
		{"a field", func(m []byte) (*Manifest, error) {
			var e env
			return &e.Manifest, json.Unmarshal(wrap(`{"manifest":`, m, `}`), &e)
		}},
		{"a pointer field", func(m []byte) (*Manifest, error) {
			var e ptrEnv
			return e.Manifest, json.Unmarshal(wrap(`{"manifest":`, m, `}`), &e)
		}},
		{"a slice's element", func(m []byte) (*Manifest, error) {
			var ms []Manifest
			err := json.Unmarshal(wrap(`[`, m, `]`), &ms)
			if len(ms) == 0 {
				return nil, err
			}
			return &ms[0], err
		}},
		{"a map's value", func(m []byte) (*Manifest, error) {
			var ms map[string]*Manifest
			err := json.Unmarshal(wrap(`{"v":`, m, `}`), &ms)
			return ms["v"], err
		}},
		{"a Decoder", func(m []byte) (*Manifest, error) {
			var got Manifest
			return &got, json.NewDecoder(bytes.NewReader(m)).Decode(&got)
		}},
	}
	for _, d := range decodes {
		t.Run(d.name, func(t *testing.T) {
			data, err := refused.ToJSON()
			require.NoError(t, err)
			_, err = d.decode(data)
			require.Error(t, err, "a manifest that records prefix x//p was decoded")
			assert.True(t, floor.Refused(err), "not refused as the floor refuses: %v", err)
			assert.ErrorContains(t, err, `prefix "x//p"`)

			data, err = good.ToJSON()
			require.NoError(t, err)
			want, err := FromJSON(data)
			require.NoError(t, err)
			got, err := d.decode(data)
			require.NoError(t, err)
			assert.Equal(t, want, got, "decoded as FromJSON decodes it")
		})
	}
	t.Run("null", func(t *testing.T) {
		e := env{Manifest: Manifest{UploadID: "kept"}}
		require.NoError(t, json.Unmarshal([]byte(`{"manifest":null}`), &e))
		assert.Equal(t, "kept", e.Manifest.UploadID)
	})
}

// wrap is m between before and after.
func wrap(before string, m []byte, after string) []byte {
	return append(append([]byte(before), m...), after...)
}
