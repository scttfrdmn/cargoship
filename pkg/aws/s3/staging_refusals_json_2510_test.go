package s3

import (
	"bytes"
	"encoding/json"
	"errors"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestStagingRefusals_LogsEachKeyOnce pins R2 of #2510's round-2 review. A
// refusal that isn't a StagingError is counted under the kind "error", and
// the line gave the first refusal's error as "error" too, so a JSON log had
// "error":2,"error":"boom": a key twice, of which a JSON reader keeps the
// last, losing the count. The first error is "first_error".
func TestStagingRefusals_LogsEachKeyOnce(t *testing.T) {
	var buf bytes.Buffer
	r := stagingRefusals{parts: 3}
	r.add(errors.New("boom"))
	r.add(errors.New("bang"))
	r.log(slog.New(slog.NewJSONHandler(&buf, nil)), "archives/a.tar.zst", "upload-1", nil)

	line := bytes.TrimSpace(buf.Bytes())
	require.NotEmpty(t, line)
	dec := json.NewDecoder(bytes.NewReader(line))
	tok, err := dec.Token()
	require.NoError(t, err)
	require.Equal(t, json.Delim('{'), tok)
	seen := map[string]int{}
	for dec.More() {
		key, err := dec.Token()
		require.NoError(t, err)
		seen[key.(string)]++
		var skip json.RawMessage
		require.NoError(t, dec.Decode(&skip))
	}
	for key, n := range seen {
		assert.Equal(t, 1, n, "%q is in the line %d times: %s", key, n, line)
	}

	var got map[string]any
	require.NoError(t, json.Unmarshal(line, &got))
	assert.Equal(t, float64(2), got["error"], "the refusals counted under the kind \"error\": %s", line)
	assert.Equal(t, "boom", got["first_error"], "%s", line)
}
