package cmd

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestCreateKeys_BitsZeroIsTheDefault pins #1760 review round 2: --bits 0 is
// the default RSA size, 4096 (gpg.NewKeyPair), and was refused as under 1024.
// Without --email the command stops at the key options, after the --bits
// check, so no key is generated.
func TestCreateKeys_BitsZeroIsTheDefault(t *testing.T) {
	_, err := runRootAll(t, "create", "keys", "--name", "n", "--no-passphrase", "--destination", t.TempDir(),
		"--type", "rsa", "--bits", "0")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "email is required", "--bits 0 must pass the --bits check")
}

// TestCreateKeys_X25519RefusesBits pins #1760 review round 2: an X25519 key
// has no bit length, so --bits with --type x25519 was ignored without a word.
// It is a usage error, and no key is written. --type is package state, so the
// next command tree must start with it unset: an RSA --bits after this test
// was refused.
func TestCreateKeys_X25519RefusesBits(t *testing.T) {
	dest := t.TempDir()
	out, err := runRootAll(t, "create", "keys", "--name", "n", "--email", "a@b.c", "--no-passphrase",
		"--destination", dest, "--type", "x25519", "--bits", "2048")
	require.Error(t, err, "accepted:\n%s", out)
	assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
	assert.Contains(t, err.Error(), "--bits")
	assert.NoFileExists(t, filepath.Join(dest, "private.key"))

	_, err = runRootAll(t, "create", "keys", "--name", "n", "--no-passphrase", "--destination", dest, "--bits", "1024")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "email is required", "the next tree's --type must be unset, not x25519")
}

// TestGhostshipRunConfig_BadWriterIDIsAUsageError pins #1760 review round 2:
// with --config, a bad --writer-id exited 1, where every other form of
// ghostship run exits 2.
func TestGhostshipRunConfig_BadWriterIDIsAUsageError(t *testing.T) {
	configHome(t, "aws:\n  region: us-east-1\n")
	out, err := runWithConfig(t, "ghostship", "run", "--config", ghostshipBox(t, t.TempDir(), ""), "--writer-id", "a/b", "--once")
	require.Error(t, err, "accepted:\n%s", out)
	assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
	assert.Contains(t, err.Error(), "--writer-id")
}

// TestFlagHelp_SaysTheBounds pins #1760 review round 2: the help of a flag
// #1651 bounds says what it takes.
func TestFlagHelp_SaysTheBounds(t *testing.T) {
	root := NewRootCmd(&bytes.Buffer{})
	usage := func(path, flag string) string {
		t.Helper()
		c, _, err := root.Find(strings.Fields(path))
		require.NoError(t, err, path)
		f := c.LocalFlags().Lookup(flag)
		require.NotNil(t, f, "%s --%s", path, flag)
		return f.Usage
	}
	for _, tc := range []struct{ path, flag string }{
		{"balance", "threshold"},
		{"create keys", "bits"},
		{"profile collect", "duration"},
	} {
		t.Run(tc.path+" --"+tc.flag, func(t *testing.T) {
			got := usage(tc.path, tc.flag)
			switch tc.flag {
			case "threshold":
				assert.Contains(t, got, "1 or more")
			case "bits":
				assert.Contains(t, got, "1024 or more")
				assert.Contains(t, got, "0 for the default (4096)")
				assert.Contains(t, got, "x25519")
			case "duration":
				assert.Contains(t, got, "1 or more")
				assert.Contains(t, got, "--trace")
				assert.NotContains(t, got, "for CPU profiling")
			}
		})
	}
}
