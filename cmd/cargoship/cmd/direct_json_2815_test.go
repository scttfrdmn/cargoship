package cmd

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestDirectPrints_JSONStaysJSON pins --json through a command's own
// encoder on termsafe.Stdout, not cobra's writer: config --show --format
// json encodes the config with json.NewEncoder(termsafe.Stdout()), and a
// name in it, here aws.profile, holds ESC, the C1 CSI, a bidi override,
// DEL and a carriage return. On a terminal the document is still JSON, it
// decodes to the same name, and none of those reaches the terminal raw
// (encoding/json writes ESC and CR as \u001b and \r; termsafe writes the
// rest as \u009b, \u202e and \u007f). Piped, it is the bytes the command
// wrote before #2815's second change.
func TestDirectPrints_JSONStaysJSON(t *testing.T) {
	configHome(t, "aws:\n  region: us-east-1\n  profile: \"x\\e[2J\\x9b2J\\u202eabc\\x7f\\rend\"\n")
	const name = "x\x1b[2J\u009b2J\u202eabc\x7f\rend"

	raw, _, err := runAsMain(t, printsRaw, "config", "--show", "--format", "json")
	require.NoError(t, err)
	for _, mode := range []printMode{printsPiped, printsTerminal} {
		out, stderr, err := runAsMain(t, mode, "config", "--show", "--format", "json")
		require.NoError(t, err, stderr)
		require.True(t, json.Valid([]byte(out)), "mode %d: stdout is JSON:\n%s", mode, out)
		var doc any
		require.NoError(t, json.Unmarshal([]byte(out), &doc))
		assert.Contains(t, jsonStrings(doc), name, "mode %d: the document decodes to the name", mode)
		if mode == printsPiped {
			assert.Equal(t, raw, out, "piped, stdout is the bytes it was")
			continue
		}
		for _, b := range []string{"\x1b", "\u009b", "\u202e", "\x7f", "\r"} {
			assert.NotContains(t, out, b, "a terminal's --json holds no %q raw", b)
		}
		assert.Contains(t, out, `x\u001b[2J\u009b2J\u202eabc\u007f\rend`, "each is written as a JSON escape")
	}
}

// jsonStrings returns each string in a decoded JSON document.
func jsonStrings(v any) []string {
	switch v := v.(type) {
	case string:
		return []string{v}
	case []any:
		var out []string
		for _, e := range v {
			out = append(out, jsonStrings(e)...)
		}
		return out
	case map[string]any:
		var out []string
		for _, e := range v {
			out = append(out, jsonStrings(e)...)
		}
		return out
	}
	return nil
}
