package manifest

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestExtractGitMetadata_ReportsWhyItFailed pins #2317's review: every
// failure was a zero-value GitMetadata and a nil error, so a caller couldn't
// tell a source outside every repository from git refusing the repository it
// is in ("detected dubious ownership", as when running as root on a NAS
// share), or from git running past its timeout. upload --git-metadata said
// "not in a git repository" of all of them, with exit 2. Each is its own
// error now.
func TestExtractGitMetadata_ReportsWhyItFailed(t *testing.T) {
	skipIfNoGit(t)

	t.Run("a repository with no commit", func(t *testing.T) {
		dir := t.TempDir()
		mustGit(t, dir, "init", "-b", "main")
		meta, err := ExtractGitMetadata(dir)
		require.ErrorIs(t, err, ErrNoGitCommit)
		assert.Nil(t, meta)
	})
	t.Run("inside the .git directory", func(t *testing.T) {
		dir := t.TempDir()
		initRepo(t, dir)
		meta, err := ExtractGitMetadata(filepath.Join(dir, ".git"))
		require.ErrorIs(t, err, ErrNotGitWorkTree)
		assert.Nil(t, meta)
	})
	t.Run("git refuses the repository", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("the fake git is a shell script")
		}
		dir := t.TempDir()
		initRepo(t, dir)
		bin := t.TempDir()
		msg := "fatal: detected dubious ownership in repository at '" + dir + "'\n" +
			"To add an exception for this directory, call:\n\n\tgit config --global --add safe.directory " + dir
		script := fmt.Sprintf("#!/bin/sh\ncat >&2 <<'CARGOSHIP_TEST_END'\n%s\nCARGOSHIP_TEST_END\nexit 128\n", msg)
		require.NoError(t, os.WriteFile(filepath.Join(bin, "git"), []byte(script), 0o700))
		t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

		meta, err := ExtractGitMetadata(dir)
		require.Error(t, err)
		assert.Nil(t, meta)
		assert.NotErrorIs(t, err, ErrNotGitWorkTree)
		assert.NotErrorIs(t, err, ErrNoGitCommit)
		assert.Contains(t, err.Error(), "exit status 128")
		assert.Contains(t, err.Error(), "detected dubious ownership in repository at '"+dir+"' To add an exception",
			"git's message, on one line")
		assert.NotContains(t, err.Error(), "\n")
		assert.NotContains(t, err.Error(), "\t")
	})
}

// TestGitMessage_IsSanitized: git's stderr, repeated in an error, is one line
// of printable text, capped at maxGitMessage bytes on a rune boundary.
func TestGitMessage_IsSanitized(t *testing.T) {
	for _, tc := range []struct{ name, in, want string }{
		{"empty", "", ""},
		{"trimmed", "  fatal: x\n", "fatal: x"},
		{"lines joined", "fatal: a\n\nhint: b\r\n", "fatal: a hint: b"},
		{"control characters", "fatal: \x1b[31mred\x1b[0m\x00", "fatal: [31mred [0m"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, gitMessage(tc.in))
		})
	}
	long := gitMessage("fatal: " + strings.Repeat("é", maxGitMessage))
	assert.LessOrEqual(t, len(long), maxGitMessage+len("…"))
	assert.True(t, strings.HasSuffix(long, "é…"), "cut on a rune boundary: %q", long[len(long)-8:])
}
