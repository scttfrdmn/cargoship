package cmd

import (
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestIsInteractive: a file that isn't a terminal can't answer the --auto-tier
// prompt (#1242), and a reader a caller set (a scripted answer) can.
func TestIsInteractive(t *testing.T) {
	f, err := os.Open(os.DevNull)
	require.NoError(t, err)
	defer func() { _ = f.Close() }()
	assert.False(t, isInteractive(f), "the null device is not a terminal")

	r, w, err := os.Pipe()
	require.NoError(t, err)
	defer func() { _ = r.Close(); _ = w.Close() }()
	assert.False(t, isInteractive(r), "a pipe (echo y | cargoship …) is not a terminal")

	assert.True(t, isInteractive(strings.NewReader("y\n")))
}
