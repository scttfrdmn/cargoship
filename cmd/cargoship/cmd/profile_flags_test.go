package cmd

import (
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestProfileFlags_NotShared pins the #1318 item, the #1297 shape: `profile
// collect --output-dir` and `profile list --dir` were bound to one
// package-level variable, so setting one set the other, and a value parsed by
// one command stayed for the next in the same process.
func TestProfileFlags_NotShared(t *testing.T) {
	c := NewProfileCmd()
	collect, _, err := c.Find([]string{"collect"})
	require.NoError(t, err)
	list, _, err := c.Find([]string{"list"})
	require.NoError(t, err)

	require.NoError(t, collect.Flags().Set("output-dir", "/collect-dir"))
	assert.Equal(t, "", list.Flags().Lookup("dir").Value.String(),
		"profile list --dir must not take profile collect's --output-dir")

	require.NoError(t, list.Flags().Set("dir", "/list-dir"))
	assert.Equal(t, "/collect-dir", collect.Flags().Lookup("output-dir").Value.String(),
		"profile collect --output-dir must not take profile list's --dir")
}

// TestProfileCollectAndList_OwnDirs: collect writes into its --output-dir and
// list reads its own --dir, each from its own flag (#1318).
func TestProfileCollectAndList_OwnDirs(t *testing.T) {
	out := t.TempDir()
	run := func(args ...string) string {
		t.Helper()
		var err error
		s := captureStdout(t, func() {
			c := NewProfileCmd()
			c.SetOut(io.Discard)
			c.SetErr(io.Discard)
			c.SetArgs(args)
			err = c.Execute()
		})
		require.NoError(t, err, "profile %v", args)
		return s
	}

	run("collect", "--goroutine", "--output-dir", out)
	matches, err := filepath.Glob(filepath.Join(out, "goroutine-*.prof"))
	require.NoError(t, err)
	require.Len(t, matches, 1, "collect writes into --output-dir")

	empty := t.TempDir()
	assert.Contains(t, run("list", "--dir", out), filepath.Base(matches[0]))
	assert.NotContains(t, run("list", "--dir", empty), filepath.Base(matches[0]))
	_, err = os.Stat(matches[0])
	require.NoError(t, err)
}
