//go:build integration

package cmd

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestUpload_RefusesForceRestartWithResume pins #2894: upload --force-restart
// --resume was accepted and --resume dropped, as --force-restart skips the
// resume detection. With an interrupted upload there, a new one started, and
// the interrupted one's chunks and state stayed, billed, without a word. The
// two ask for opposite things, so the pair is a usage error, refused before
// any request. An explicit =false asks for nothing (#2708), so either flag
// set to false beside the other is no conflict.
func TestUpload_RefusesForceRestartWithResume(t *testing.T) {
	e := newUploadEmulator(t)
	src := smallTree(t)
	for _, args := range [][]string{
		{"--force-restart", "--resume"},
		{"--resume", "--force-restart=true"},
	} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			out, err := e.upload(t, src, "fr-2894", args...)
			require.Error(t, err, out)
			assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
			assert.Contains(t, err.Error(), "--force-restart and --resume")
			assert.Empty(t, e.keys(t, "fr-2894"), "nothing may be uploaded")
		})
	}

	for i, args := range [][]string{
		{"--force-restart", "--resume=false"},
		{"--force-restart=false", "--resume"},
	} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			prefix := "fr-2894-ok-" + string(rune('a'+i))
			out, err := e.upload(t, src, prefix, args...)
			require.NoError(t, err, out)
			assert.NotEmpty(t, e.keys(t, prefix), out)
		})
	}
}
