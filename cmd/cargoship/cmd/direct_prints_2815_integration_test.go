//go:build integration

package cmd

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestTerminalSafe_ADirectPrintCantActOnTheTerminal pins #2815's second
// change over a command that prints itself, with termsafe.Printf, rather
// than through cobra's writers: list --verbose names each file's key, and a
// version planted under the prefix, by anyone who may store objects there,
// names a key holding terminal escapes. Run as main runs it, with the
// process's stdout and stderr, none of those bytes reaches a terminal.
// Piped, stdout is data and keeps them, as it did before.
func TestTerminalSafe_ADirectPrintCantActOnTheTerminal(t *testing.T) {
	e := newUploadEmulator(t)
	prefix := fmt.Sprintf("direct2815-%d", time.Now().UnixNano())
	v1, _ := e.datasetOf2662(t, prefix)
	// #3168: a direct file's key, in the one form a manifest records it in.
	rel := manifest.UploadKey(prefix, v1.UploadID, "files/notes/x\x1b[2J\u009b2J\u202eabc\x7f\r.txt")
	e.plantKey2662(t, prefix, v1, rel)
	args := []string{"list", "s3://" + e.bucket + "/" + prefix + "/uploads/" + v1.UploadID,
		"--verbose", "--region", testRegion}

	stdout, stderr, err := runAsMain(t, printsTerminal, args...)
	require.NoError(t, err, "stderr:\n%s", stderr)
	t.Logf("stdout:\n%s\nstderr:\n%s", stdout, stderr)
	for _, b := range unsafe2815 {
		assert.NotContains(t, stdout, b, "a terminal's stdout")
		assert.NotContains(t, stderr, b, "stderr")
	}
	assert.Contains(t, stdout, `/files/notes/x\x1b[2J\u009b2J\u202eabc\u007f\r.txt`, "list names the key, escaped")

	stdout, stderr, err = runAsMain(t, printsPiped, args...)
	require.NoError(t, err, "stderr:\n%s", stderr)
	assert.Contains(t, stdout, "S3 Key: "+rel, "piped stdout keeps the key's bytes")
	for _, b := range unsafe2815 {
		assert.NotContains(t, stderr, b, "stderr, with stdout piped")
	}
}
