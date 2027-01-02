//go:build integration

package cmd

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// unsafe2815 is what a key planted for #2815 holds that can act on a
// terminal: ESC's clear screen, the C1 CSI, a bidi override, DEL and a
// carriage return.
var unsafe2815 = []string{"\x1b", "\u009b", "\u202e", "\x7f", "\r"}

// TestTerminalSafe_APlantedKeyCantActOnTheTerminal pins #2815 over the
// commands that print through cobra's writers: a version planted under the
// prefix, by anyone who may store objects there, names a key holding
// terminal escapes. Each command names that key, in its report, a warning
// or its error, which main logs to stderr, and none of those bytes reaches
// the terminal: stderr is always made terminal-safe, and stdout when it is
// a terminal. Piped, stdout is data and keeps them; --json stays JSON that
// decodes to the key either way.
func TestTerminalSafe_APlantedKeyCantActOnTheTerminal(t *testing.T) {
	e := newUploadEmulator(t)
	prefix := fmt.Sprintf("term2815-%d", time.Now().UnixNano())
	v1, v2 := e.datasetOf2662(t, prefix)
	// #3168: the key is another upload's file, in the one form a manifest
	// records a direct file's key in.
	other := e.otherUpload2662(t, prefix)
	key := manifest.UploadKey(prefix, other.UploadID, "files/notes/x\x1b[2J\u009b2J\u202eabc\x7f\r.txt")
	e.putObject(t, key, "cargoship-test 2815: an object a planted version names\n")
	e.plantKey2662(t, prefix, v1, key)
	const escaped = `x\x1b[2J\u009b2J\u202eabc\u007f\r.txt`
	url := "s3://" + e.bucket + "/" + prefix

	// run runs args as main does: through NewTerminalRootCmd, and an error
	// logged as reportAndCode logs it, by the logger the command installed.
	run := func(t *testing.T, terminal bool, args ...string) (stdout, stderr string) {
		t.Helper()
		var out, errOut bytes.Buffer
		root := NewTerminalRootCmd(&out, &errOut, terminal, "test")
		root.SetArgs(append(args, "--region", testRegion))
		if err := root.Execute(); err != nil {
			slog.Error("error executing command, quitting", "error", err)
		}
		return out.String(), errOut.String()
	}
	commands := [][]string{
		{"dataset", "prune", url, "--dataset-id", v2.DatasetID, "--keep-last", "1", "--dry-run"},
		{"lifecycle", "tag-existing", url, "--dry-run"},
		{"delete", url + "/uploads/" + v1.UploadID, "--dry-run"},
	}
	for _, args := range commands {
		t.Run(strings.Join(args[:2], " "), func(t *testing.T) {
			stdout, stderr := run(t, true, args...)
			t.Logf("stdout:\n%s\nstderr:\n%s", stdout, stderr)
			for _, b := range unsafe2815 {
				assert.NotContains(t, stdout, b, "a terminal's stdout")
				assert.NotContains(t, stderr, b, "stderr")
			}
			assert.Contains(t, stdout+stderr, escaped, "the command names the key, escaped")

			_, stderr = run(t, false, args...)
			for _, b := range unsafe2815 {
				assert.NotContains(t, stderr, b, "stderr, with stdout piped")
			}
		})
	}

	// Piped, stdout is data: tag-existing's report names the key as it is.
	stdout, _ := run(t, false, "lifecycle", "tag-existing", url, "--dry-run")
	assert.Contains(t, stdout, strings.TrimPrefix(key, prefix+"/"), "piped stdout keeps the key's bytes")

	// --json stays JSON, and decodes to the key, on a terminal and piped.
	for _, terminal := range []bool{true, false} {
		stdout, _ := run(t, terminal, "lifecycle", "tag-existing", url, "--dry-run", "--json")
		require.True(t, json.Valid([]byte(stdout)), "terminal %v: stdout is JSON:\n%s", terminal, stdout)
		var report struct {
			KeptObjects []struct {
				Key string `json:"key"`
			} `json:"kept_objects"`
		}
		require.NoError(t, json.Unmarshal([]byte(stdout), &report))
		require.Len(t, report.KeptObjects, 1, "terminal %v", terminal)
		assert.Equal(t, key, report.KeptObjects[0].Key, "terminal %v: the JSON decodes to the key", terminal)
		if terminal {
			for _, b := range unsafe2815 {
				assert.NotContains(t, stdout, b, "a terminal's --json")
			}
		}
	}
}
