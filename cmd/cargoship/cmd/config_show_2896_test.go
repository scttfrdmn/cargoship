package cmd

import (
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"

	"github.com/scttfrdmn/cargoship/internal/floor"
	"github.com/scttfrdmn/cargoship/pkg/config"
)

// showReadKeysConfig sets read keys of every section, cost_control's among
// them. It set keys nothing reads too, until #3171 made config --show refuse
// them (TestUnreadConfigKeys_RefusedByTheConfigReaders_3171).
const showReadKeysConfig = `aws:
  region: eu-west-2
storage:
  default_storage_class: standard-ia
  kms_key_id: alias/show
  sse_encryption: true
security:
  require_encryption: true
magika:
  enabled: true
  batch_size: 7
cost_control:
  budget_store_location: /var/lib/cargoship/budgets
  require_live_pricing: true
  upload_history_location: true
  pricing:
    discounts:
      - name: EDP
        percent: 8
`

// TestConfigShow_ShowsWhatTheCommandsRead pins #2896: config --show printed
// config.Config: none of the cost_control keys the commands read
// (budget_store_location, require_live_pricing, upload_history_location,
// pricing), 27 keys nothing reads, and, with --format json, Go's field
// names (AWS, DefaultStorageClass) for the file's. It shows each key the
// commands read now, under the file's own name, with the value they take;
// a file with a key nothing reads it refuses (#3171).
func TestConfigShow_ShowsWhatTheCommandsRead(t *testing.T) {
	configHome(t, showReadKeysConfig)

	want := map[string]map[string]any{
		"aws":      {"region": "eu-west-2", "profile": ""},
		"storage":  {"default_storage_class": "STANDARD_IA", "kms_key_id": "alias/show", "sse_encryption": true},
		"security": {"require_encryption": true},
		"cost_control": {"budget_store_location": "/var/lib/cargoship/budgets", "require_live_pricing": true,
			// A boolean, as the file gives it: a quoted "true" in the file
			// would be a path (#2618).
			"upload_history_location": true},
	}
	for _, format := range []string{"yaml", "json"} {
		t.Run(format, func(t *testing.T) {
			body := runRootStdout(t, "config", "--show", "--format", format)
			var got map[string]map[string]any
			if format == "json" {
				require.NoError(t, json.Unmarshal([]byte(body), &got), body)
			} else {
				require.NoError(t, yaml.Unmarshal([]byte(body), &got), body)
			}
			assert.ElementsMatch(t, []string{"aws", "storage", "security", "magika", "cost_control"},
				slices.Collect(maps.Keys(got)), "the sections the commands read, by the file's names:\n%s", body)
			for section, keys := range want {
				for k, v := range keys {
					assert.Equal(t, v, got[section][k], "%s.%s:\n%s", section, k, body)
				}
			}
			assert.Equal(t, true, got["magika"]["enabled"], body)
			assert.EqualValues(t, 7, got["magika"]["batch_size"], body)
			pricing, ok := got["cost_control"]["pricing"].(map[string]any)
			require.True(t, ok, "cost_control.pricing is shown:\n%s", body)
			assert.Len(t, pricing["discounts"], 1, body)

			for _, field := range []string{"AWS", "DefaultStorageClass"} {
				assert.NotContains(t, body, field, "a Go field name is shown")
			}
		})
	}
}

// TestConfigShow_ShowsTheDefaultsOfAFileThatSetsNothing: with no config file,
// --show prints the read keys with what the commands take: no region, the
// server-side encryption on, Magika off.
func TestConfigShow_ShowsTheDefaultsOfAFileThatSetsNothing(t *testing.T) {
	configHome(t, "")
	require.NoError(t, os.Remove(filepath.Join(os.Getenv("HOME"), ".cargoship.yaml")))
	out := runRootStdout(t, "config", "--show", "--format", "json")
	var got map[string]map[string]any
	require.NoError(t, json.Unmarshal([]byte(out), &got), out)
	assert.Equal(t, "", got["aws"]["region"])
	assert.Equal(t, true, got["storage"]["sse_encryption"])
	assert.Equal(t, false, got["magika"]["enabled"])
	assert.Equal(t, false, got["security"]["require_encryption"])
	assert.Equal(t, false, got["cost_control"]["upload_history_location"])
	assert.Equal(t, "", got["cost_control"]["budget_store_location"])

	// Every key the commands read is shown, by its dotted name.
	var shown []string
	var walk func(prefix string, m map[string]any)
	walk = func(prefix string, m map[string]any) {
		for k, v := range m {
			shown = append(shown, prefix+k)
			if sub, ok := v.(map[string]any); ok {
				walk(prefix+k+".", sub)
			}
		}
	}
	var all map[string]any
	require.NoError(t, json.Unmarshal([]byte(out), &all), out)
	walk("", all)
	for _, k := range config.ReadKeys() {
		if k == floor.Key {
			continue // #3166: the format floor marks the file, and sets nothing to show
		}
		assert.Contains(t, shown, k, "a key the commands read isn't shown")
	}
}

// TestConfigShow_ShowsAnUploadHistoryPath: a path given as
// upload_history_location is shown as the path.
func TestConfigShow_ShowsAnUploadHistoryPath(t *testing.T) {
	configHome(t, "cost_control:\n  upload_history_location: /var/log/cargoship-history.jsonl\n")
	out := runRootStdout(t, "config", "--show", "--format", "json")
	var got map[string]map[string]any
	require.NoError(t, json.Unmarshal([]byte(out), &got), out)
	assert.Equal(t, "/var/log/cargoship-history.jsonl", got["cost_control"]["upload_history_location"])
}
