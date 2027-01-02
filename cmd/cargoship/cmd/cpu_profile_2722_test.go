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
// --profile of their own, so one flag meant two things. The root's --profile
// was kept for a release as a deprecated alias, and is gone (#3171,
// TestRemovedFlags_3171).
func TestCPUProfile_2722(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
	}{
		{name: "--cpu-profile before the command", args: []string{"--cpu-profile", "info", "not-a-url"}},
		{name: "--cpu-profile after the command", args: []string{"info", "--cpu-profile", "not-a-url"}},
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
			assert.NotContains(t, stdout, "deprecated")
			assert.NotContains(t, stderr, "deprecated")
		})
	}
}

// TestCPUProfile_2722AWSProfileIsTheCommandsOwn pins #2722's edge: on a
// command with an AWS --profile of its own, --profile is that, wherever it
// is given, and it never turns on CPU profiling or prints a notice. Given
// before the command, it takes the next word as its value, as cobra takes a
// flag the root doesn't have (#3171: the root's --profile is gone), so the
// command is the word after that, unknown, exit 2.
func TestCPUProfile_2722AWSProfileIsTheCommandsOwn(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{name: "dashboard --profile lab, with no S3 target", args: []string{"dashboard", "--profile", "lab"},
			want: "--profile applies only to an S3 target's views"},
		{name: "--profile before balance takes it", args: []string{"--profile", "balance", "s3://b/p"},
			want: `unknown command "s3://b/p" for "cargoship"`},
		{name: "--profile before fleet status takes fleet", args: []string{"--profile", "fleet", "status", "s3://b/p"},
			want: `unknown command "status" for "cargoship"`},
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
