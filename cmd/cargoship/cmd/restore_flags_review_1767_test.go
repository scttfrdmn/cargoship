package cmd

import (
	"math"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestRestoreFlags_ReviewRefusals pins the #1767 review of the #1651 flag
// checks:
//   - the math.IsInf refusal of --max-restore-cost and the overflow refusal
//     of --cache-gb had no test;
//   - --cache-gb past the most the chunk cache can hold said it "must be 0
//     or more", which it was; it now names the maximum;
//   - --max-restore-cost 0 says how to have no cap.
func TestRestoreFlags_ReviewRefusals(t *testing.T) {
	maxGB := strconv.FormatInt(math.MaxInt64>>30, 10)
	over := strconv.FormatInt(math.MaxInt64>>30+1, 10)
	require.Equal(t, "8589934591", maxGB, "the most GB whose bytes fit an int64")
	tooMany := "--cache-gb must be 8589934591 or less (the most GB whose bytes fit in 64 bits), got " + over
	// Where the flag is deprecated (#2008) the refusal says so (#2024).
	noEffect := func(cmd string) string {
		return "--cache-gb has no effect on cargoship " + cmd + ", which keeps no chunk cache (#2008); omit the flag (got " +
			over + ", and a value given must still be 8589934591 or less)"
	}
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"restore --max-restore-cost Inf", []string{"restore", restoreFlagUpload, "SRC", "--all", "--max-restore-cost", "Inf"},
			"--max-restore-cost must be a finite amount; omit the flag for no cap (got +Inf)"},
		{"browse --max-restore-cost +Inf", []string{"browse", restoreFlagUpload, "SRC", "--max-restore-cost", "+Inf"},
			"--max-restore-cost must be a finite amount; omit the flag for no cap (got +Inf)"},
		{"restore --max-restore-cost 0", []string{"restore", restoreFlagUpload, "SRC", "--all", "--max-restore-cost", "0"},
			"--max-restore-cost must be more than 0; omit the flag for no cap (got 0)"},
		{"browse --max-restore-cost -1", []string{"browse", restoreFlagUpload, "SRC", "--max-restore-cost", "-1"},
			"--max-restore-cost must be more than 0; omit the flag for no cap (got -1)"},
		{"restore --cache-gb past the maximum", []string{"restore", restoreFlagUpload, "SRC", "--all", "--cache-gb", over}, noEffect("restore")},
		{"browse --cache-gb past the maximum", []string{"browse", restoreFlagUpload, "SRC", "--cache-gb", over}, noEffect("browse")},
		{"shell --cache-gb past the maximum", []string{"shell", restoreFlagUpload, "--cache-gb", over}, tooMany},
		{"restore jobs download --cache-gb past the maximum", []string{"restore", "jobs", "download", "job1", "--cache-gb", over}, noEffect("restore jobs download")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reqs, err := runRestoreFlagCmd(t, tc.args...)
			require.Error(t, err, "%v was accepted", tc.args)
			assert.Equal(t, ExitUsage, ExitCode(err), "%v: %v", tc.args, err)
			assert.Contains(t, err.Error(), tc.want)
			assert.Empty(t, reqs, "refused before any S3 request")
		})
	}

	// The maximum itself is a size the chunk cache takes: the run goes on to
	// S3, which the fake refuses.
	reqs, err := runRestoreFlagCmd(t, "restore", restoreFlagUpload, "SRC", "--all", "--cache-gb", maxGB)
	require.Error(t, err, "the fake S3 refuses every read")
	assert.NotEqual(t, ExitUsage, ExitCode(err), "--cache-gb %s: %v", maxGB, err)
	assert.NotEmpty(t, reqs, "--cache-gb %s reached S3", maxGB)
}

// TestShell_CacheGBIsCheckedWithoutAURL pins the #1767 review: shell checked
// --cache-gb only when given an upload URL. Without one it started the
// generic REPL, which has no chunk cache, and the bad value was taken without
// a word.
func TestShell_CacheGBIsCheckedWithoutAURL(t *testing.T) {
	for _, gb := range []string{"-1", strconv.FormatInt(math.MaxInt64>>30+1, 10)} {
		t.Run(gb, func(t *testing.T) {
			// Before the fix the REPL ran: an empty stdin ends it at once.
			in, err := os.Create(filepath.Join(t.TempDir(), "stdin"))
			require.NoError(t, err)
			orig := os.Stdin
			os.Stdin = in
			defer func() { os.Stdin = orig; _ = in.Close() }()

			_, err = runRestoreFlagCmd(t, "shell", "--cache-gb", gb)
			require.Error(t, err, "shell --cache-gb %s with no URL was accepted", gb)
			assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
			assert.Contains(t, err.Error(), "--cache-gb must be")
		})
	}
}
