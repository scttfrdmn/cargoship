package cmd

import (
	"bytes"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// writeEditor writes a stand-in $EDITOR that replaces the file it is given
// with content. config --edit's private copy is made in a directory of the
// test's (editCopiesInTestDir).
func writeEditor(t *testing.T, content string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the stand-in editor is a POSIX shell script")
	}
	editCopiesInTestDir(t)
	src := filepath.Join(t.TempDir(), "new-content.yaml")
	require.NoError(t, os.WriteFile(src, []byte(content), 0o600))
	p := filepath.Join(t.TempDir(), "editor.sh")
	require.NoError(t, os.WriteFile(p, []byte("#!/bin/sh\ncat '"+src+"' > \"$1\"\n"), 0o700))
	return p
}

// editCopiesInTestDir has config --edit make its private copy, which it
// keeps when it refuses an edit (#2709 review round 6, 2), in a directory
// the test removes, not the user's temporary directory.
func editCopiesInTestDir(t *testing.T) {
	t.Helper()
	t.Setenv("TMPDIR", t.TempDir())
}

// TestConfigEdit_InvalidResultFails pins #1045: `config --edit` printed a
// validation failure and exited 0, so a script (or a user who missed the
// line) carried on with a config that can't be loaded.
func TestConfigEdit_InvalidResultFails(t *testing.T) {
	tests := []struct {
		name    string
		content string
		wantErr bool
	}{
		{"unparseable YAML", "aws: [broken\n", true},
		// #2616: as the commands check it: they refuse a magika.timeout of
		// 0s, and take a value of a key none of them reads.
		{"fails validation", "magika:\n  timeout: 0s\n", true},
		{"a key nothing reads", "cargohold:\n  shard_strategy: no-such-strategy\n", false},
		{"valid", "aws:\n  region: eu-west-1\n", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("USERPROFILE", home)
			path := filepath.Join(t.TempDir(), "cargoship.yaml")
			require.NoError(t, os.WriteFile(path, []byte("aws:\n  region: us-west-2\n"), 0o600))
			t.Setenv("EDITOR", writeEditor(t, tt.content))
			t.Setenv("VISUAL", "")
			prev := configFile
			t.Cleanup(func() { configFile = prev })

			var out bytes.Buffer
			root := NewRootCmd(&out)
			root.SetArgs([]string{"config", "--edit", "--file", path})
			root.SetOut(&out)
			root.SetErr(&out)
			var err error
			captureStdout(t, func() { err = root.Execute() })

			if !tt.wantErr {
				assert.NoError(t, err)
				return
			}
			require.Error(t, err, "an edited config that fails validation must not exit 0")
			assert.Contains(t, err.Error(), path)
			assert.Equal(t, ExitError, ExitCode(err), "%v", err)
		})
	}
}
