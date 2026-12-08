package cmd

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// restoreFlagUpload is an upload URL for the #1651 restore-flag tests.
const restoreFlagUpload = "s3://b/p/uploads/20261201-a1b2c3d4"

// runRestoreFlagCmd runs args under configHome, with SRC for a fresh
// directory, and returns the S3 requests made and the error.
func runRestoreFlagCmd(t *testing.T, args ...string) ([]recordedReq, error) {
	t.Helper()
	fake := configHome(t, "aws:\n  region: us-east-1\n")
	src := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(src, "f"), []byte("x"), 0o600))
	args = append([]string(nil), args...)
	for i, a := range args {
		if a == "SRC" {
			args[i] = src
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	var buf bytes.Buffer
	var err error
	captureStdout(t, func() {
		root := NewRootCmd(&buf)
		root.SetArgs(args)
		root.SetOut(&buf)
		root.SetErr(&buf)
		err = root.ExecuteContext(ctx)
	})
	return fake.seen(), err
}

// TestRestoreFlags_BadValuesAreUsageErrors pins the #1651 item 9 restore
// flags. Each bad value was taken, and changed what the run did:
//   - --restore-days 0 or less became the default 7 days
//     (NewGlacierRestorer), so the restored copy lived for a week;
//   - --max-restore-cost 0 or less turned the cap off, so a user who meant "spend
//     nothing" had no cap at all. Unset is still no cap;
//   - --cache-gb below 0 became the default 10 GB.
//
// Each is now a usage error (exit 2), before any S3 request.
func TestRestoreFlags_BadValuesAreUsageErrors(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"restore --restore-days 0", []string{"restore", restoreFlagUpload, "SRC", "--all", "--restore-days", "0"}, "--restore-days must be 1 or more"},
		{"restore --restore-days -3", []string{"restore", restoreFlagUpload, "SRC", "--all", "--restore-days", "-3"}, "--restore-days must be 1 or more"},
		{"restore --max-restore-cost 0", []string{"restore", restoreFlagUpload, "SRC", "--all", "--max-restore-cost", "0"}, "--max-restore-cost must be more than 0"},
		{"restore --max-restore-cost -1", []string{"restore", restoreFlagUpload, "SRC", "--all", "--max-restore-cost", "-1"}, "--max-restore-cost must be more than 0"},
		{"restore --max-restore-cost NaN", []string{"restore", restoreFlagUpload, "SRC", "--all", "--max-restore-cost", "NaN"}, "--max-restore-cost must be more than 0"},
		{"restore --cache-gb -1", []string{"restore", restoreFlagUpload, "SRC", "--all", "--cache-gb", "-1"}, "--cache-gb has no effect on cargoship restore"},
		{"browse --restore-days 0", []string{"browse", restoreFlagUpload, "SRC", "--restore-days", "0"}, "--restore-days must be 1 or more"},
		{"browse --max-restore-cost 0", []string{"browse", restoreFlagUpload, "SRC", "--max-restore-cost", "0"}, "--max-restore-cost must be more than 0"},
		{"browse --cache-gb -1", []string{"browse", restoreFlagUpload, "SRC", "--cache-gb", "-1"}, "--cache-gb has no effect on cargoship browse"},
		{"shell --cache-gb -1", []string{"shell", restoreFlagUpload, "--cache-gb", "-1"}, "--cache-gb must be 0"},
		{"restore jobs download --cache-gb -1", []string{"restore", "jobs", "download", "job1", "--cache-gb", "-1"}, "--cache-gb has no effect on cargoship restore jobs download"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reqs, err := runRestoreFlagCmd(t, tc.args...)
			require.Error(t, err, "%v was accepted", tc.args)
			assert.Equal(t, ExitUsage, ExitCode(err), "%v: %v", tc.args, err)
			assert.Contains(t, err.Error(), tc.want)
			assert.Empty(t, reqs, "refused before any S3 request")
		})
	}
}

// TestRestoreFlags_DefaultsStillRun pins what #1651 keeps: an unset
// --max-restore-cost is no cap, and --cache-gb 0 is the default size, as
// restore's help says. Neither is a usage error; the run goes on to S3,
// which the fake refuses.
func TestRestoreFlags_DefaultsStillRun(t *testing.T) {
	for _, args := range [][]string{
		{"restore", restoreFlagUpload, "SRC", "--all"},
		{"restore", restoreFlagUpload, "SRC", "--all", "--cache-gb", "0"},
		{"restore", restoreFlagUpload, "SRC", "--all", "--max-restore-cost", "0.01", "--restore-days", "1"},
	} {
		reqs, err := runRestoreFlagCmd(t, args...)
		require.Error(t, err, "the fake S3 refuses every read")
		assert.NotEqual(t, ExitUsage, ExitCode(err), "%v: %v", args, err)
		assert.NotEmpty(t, reqs, "%v reached S3", args)
	}
}

// TestRestoreFlags_HelpSaysWhatZeroMeans: an unset --max-restore-cost is no
// cap, and --cache-gb 0 the default, on every command that has them (#1651).
func TestRestoreFlags_HelpSaysWhatZeroMeans(t *testing.T) {
	root := NewRootCmd(&bytes.Buffer{})
	for _, path := range [][]string{{"restore"}, {"browse"}} {
		c, _, err := root.Find(path)
		require.NoError(t, err)
		assert.Contains(t, c.Flags().Lookup("max-restore-cost").Usage, "default: no cap", "%v --max-restore-cost", path)
		assert.Contains(t, c.Flags().Lookup("restore-days").Usage, "1 or more", "%v --restore-days", path)
	}
	for _, path := range [][]string{{"restore"}, {"browse"}, {"shell"}, {"restore", "jobs", "download"}} {
		c, _, err := root.Find(path)
		require.NoError(t, err)
		assert.Contains(t, c.Flags().Lookup("cache-gb").Usage, "0 = default 10 GB", "%v --cache-gb", path)
	}
}
