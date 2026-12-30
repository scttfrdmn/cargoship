package cmd

import (
	"os"
	"path/filepath"
	"runtime/pprof"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// deprecatedProfileNotice is the notice the root's --profile prints, on
// stderr, since #2722.
const deprecatedProfileNotice = "Flag --profile has been deprecated, use --cpu-profile; for an AWS profile, set " +
	"AWS_PROFILE or use the command's own --profile"

// cpuProfileDir points the temp directory, where the CPU profile is
// written, at a directory of the test's own, and stops a profile a failed
// test left running, which would fail every later one.
func cpuProfileDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for _, v := range []string{"TMPDIR", "TMP", "TEMP"} {
		t.Setenv(v, dir)
	}
	t.Cleanup(func() {
		stopCPUProfile()
		pprof.StopCPUProfile()
	})
	return dir
}

// cpuProfiles are the CPU profile files written in dir.
func cpuProfiles(t *testing.T, dir string) []string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(dir, "cpuprofile*"))
	require.NoError(t, err)
	return files
}

// TestCPUProfile_2722 pins #2722: CPU profiling is the root's --cpu-profile.
// The root's --profile was the only way to it, and nine commands have an AWS
// --profile of their own, so one flag meant two things. The root's
// --profile still turns it on, for one release, hidden, and says on stderr
// that it is deprecated and what to use instead.
func TestCPUProfile_2722(t *testing.T) {
	for _, tc := range []struct {
		name       string
		args       []string
		deprecated bool
	}{
		{name: "--cpu-profile before the command", args: []string{"--cpu-profile", "info", "not-a-url"}},
		{name: "--cpu-profile after the command", args: []string{"info", "--cpu-profile", "not-a-url"}},
		{name: "the deprecated --profile", args: []string{"--profile", "info", "not-a-url"}, deprecated: true},
		// #3023: last, as a word after it, on a command with no AWS
		// --profile, is refused (TestProfileAlias_WordAfterItRefused_3023).
		{name: "the deprecated --profile, after the command", args: []string{"info", "not-a-url", "--profile"},
			deprecated: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ignoredFlagsEnv(t)
			dir := cpuProfileDir(t)

			stdout, stderr, err := runAsMain(t, printsRaw, tc.args...)
			require.Error(t, err, "info not-a-url fails")
			assert.NotContains(t, err.Error(), "unknown flag", stderr)
			files := cpuProfiles(t, dir)
			require.Len(t, files, 1, "the CPU profile's file:\n%s", stderr)
			fi, serr := os.Stat(files[0])
			require.NoError(t, serr)
			assert.NotZero(t, fi.Size(), "the profile was never written")
			assert.NotContains(t, stdout, "deprecated", "the notice is on stderr, not stdout")
			if tc.deprecated {
				assert.Contains(t, stderr, deprecatedProfileNotice)
			} else {
				assert.NotContains(t, stderr, "deprecated")
			}
		})
	}
}

// TestCPUProfile_2722AWSProfileIsTheCommandsOwn pins #2722's edge: on a
// command with an AWS --profile of its own, --profile is that, wherever it
// is given, and it never turns on CPU profiling or prints the root's notice.
// Given before the command, it still takes the next word as the AWS profile,
// as it did, and the command fails for its missing argument, exit 2.
func TestCPUProfile_2722AWSProfileIsTheCommandsOwn(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{name: "dashboard --profile lab, with no S3 target", args: []string{"dashboard", "--profile", "lab"},
			want: "--profile applies only to an S3 target's views"},
		{name: "--profile before balance takes its URL", args: []string{"--profile", "balance", "s3://b/p"},
			want: "accepts 1 arg(s), received 0"},
		{name: "--profile before fleet status takes its URL", args: []string{"--profile", "fleet", "status", "s3://b/p"},
			want: "accepts 1 arg(s), received 0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ignoredFlagsEnv(t)
			dir := cpuProfileDir(t)

			_, stderr, err := runAsMain(t, printsRaw, tc.args...)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
			assert.Equal(t, ExitUsage, ExitCode(err), "a usage error, exit 2: %v", err)
			assert.Empty(t, cpuProfiles(t, dir), "an AWS --profile turned on CPU profiling")
			assert.NotContains(t, stderr, "deprecated")
		})
	}
}

// TestCPUProfile_2722Help pins #2722's help: the root lists --cpu-profile,
// not --profile, and says it isn't the AWS profile; a command's AWS
// --profile says it isn't CPU profiling.
func TestCPUProfile_2722Help(t *testing.T) {
	out, err := runRootAll(t, "--help")
	require.NoError(t, err)
	assert.Contains(t, out, "--cpu-profile")
	assert.NotContains(t, out, "--profile ", "the deprecated --profile is hidden")
	line := helpLine(out, "--cpu-profile")
	assert.Contains(t, line, "AWS profile", "it says which --profile is which: %s", line)

	for _, args := range [][]string{
		{"access-check"}, {"analyze"}, {"balance"}, {"dashboard"},
		{"fleet", "lock-status"}, {"fleet", "monitor"}, {"fleet", "status"},
		{"ghostship", "init"}, {"ghostship", "scuttle"},
	} {
		out, err := runRootAll(t, append(args, "--help")...)
		require.NoError(t, err, args)
		line := helpLine(out, "--profile ")
		assert.Contains(t, line, "--cpu-profile", "%v: its --profile says it isn't CPU profiling: %s", args, line)
	}
}

// helpLine is the line of help text out that lists flag, as one of its
// flags.
func helpLine(out, flag string) string {
	for _, l := range strings.Split(out, "\n") {
		if strings.HasPrefix(strings.TrimSpace(l), flag) {
			return l
		}
	}
	return ""
}
