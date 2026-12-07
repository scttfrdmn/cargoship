//go:build integration

package cmd

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestUpload_ACorruptStateWarnsOnceOnTheCommandsStderr pins #1906: an
// upload looked for an interrupted one twice, and each look printed a raw
// "Warning: failed to load state …" line on the process's stderr for a state
// file it couldn't load, outside the command's writer. The upload says it
// once, on its own stderr.
func TestUpload_ACorruptStateWarnsOnceOnTheCommandsStderr(t *testing.T) {
	e := newUploadEmulator(t)
	bad := stateDirWithACorruptState(t)
	src := writeSourceTree(t, map[string]string{"a.txt": "alpha", "b.txt": "bravo"})

	var out string
	var err error
	raw := captureStderr(t, func() {
		_ = captureStdout(t, func() { out, err = e.upload(t, src, "skipped-1906") })
	})
	require.NoError(t, err, out)
	assert.Equal(t, 1, strings.Count(out, "upload "+bad+" can't be read, so it is skipped"),
		"once, on the command's stderr:\n%s", out)
	assert.NotContains(t, raw, bad, "nothing raw on the process's stderr")
}
