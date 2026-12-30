package cmd

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// runCommandLine runs `cargoship ARGS...` as main does: from os.Args, with no
// SetArgs, so the root reads the command line main's process has. It returns
// what the command wrote to its err writer, and its error.
func runCommandLine(t *testing.T, args ...string) (string, error) {
	t.Helper()
	saved := os.Args
	os.Args = append([]string{"cargoship"}, args...)
	defer func() { os.Args = saved }()
	var out, errOut bytes.Buffer
	var err error
	captureStdout(t, func() {
		root := NewRootCmd(&out)
		root.SetOut(&out)
		root.SetErr(&errOut)
		err = root.Execute()
	})
	return errOut.String(), err
}

// profileAliasRefusal is what the refusal of a word after the deprecated
// --profile says (#3023).
const profileAliasRefusal = "has no AWS --profile, so --profile is the deprecated --cpu-profile"

// TestProfileAlias_WordAfterItRefused_3023 pins #3023: the root's --profile
// is a deprecated switch, the --cpu-profile of #2722, so on a command with
// no AWS --profile of its own the word after it became an argument.
// `download s3://B/P --profile prod` downloaded into ./prod with the default
// credentials, and `create upload SRC ... --profile prod` uploaded ./prod as
// a second source, each exit 0. Each is now refused, exit 2, before anything
// runs, naming the word.
func TestProfileAlias_WordAfterItRefused_3023(t *testing.T) {
	for _, tc := range []struct {
		name string
		args func(src string) []string
	}{
		{"download", func(string) []string { return []string{"download", "s3://b/p/uploads/u1", "--profile", "prod"} }},
		{"create upload", func(src string) []string {
			return []string{"create", "upload", src, "--bucket", "b", "--prefix", "p", "--profile", "prod"}
		}},
		{"verify", func(string) []string { return []string{"verify", "s3://b/p/uploads/u1", "--profile", "prod"} }},
		{"browse", func(string) []string { return []string{"browse", "s3://b/p/uploads/u1", "--profile", "prod"} }},
		{"dvc export", func(string) []string { return []string{"dvc", "export", "s3://b/p/uploads/u1", "--profile", "prod"} }},
		{"before the arguments", func(string) []string { return []string{"info", "--profile", "s3://b/p/uploads/u1"} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := ignoredFlagsEnv(t)
			dir := cpuProfileDir(t)
			t.Chdir(t.TempDir())
			args := tc.args(src)
			stderr, err := runCommandLine(t, args...)
			require.Error(t, err, "%v ran:\n%s", args, stderr)
			assert.Equal(t, ExitUsage, ExitCode(err), "a usage error, exit 2: %v", err)
			assert.Contains(t, err.Error(), profileAliasRefusal)
			word := args[slices.Index(args, "--profile")+1]
			assert.Contains(t, err.Error(), `"`+word+`"`, "the refusal names the word")
			assert.Contains(t, err.Error(), "AWS_PROFILE="+word)
			assert.Empty(t, cpuProfiles(t, dir), "a refused run started a CPU profile")
			assert.NoDirExists(t, "prod", "a refused download wrote into ./prod")
		})
	}
}

// TestProfileAlias_StillASwitch_3023: the deprecated --profile is still the
// switch #2722 kept for a release where nothing takes a word for it: before
// the command, which the word after it names; last; before another flag;
// as --profile=true; and on a command with an AWS --profile of its own,
// which is that.
func TestProfileAlias_StillASwitch_3023(t *testing.T) {
	for _, tc := range []struct {
		name    string
		args    []string
		profile bool
	}{
		{"before the command", []string{"--profile", "info", "not-a-url"}, true},
		{"before a command and its subcommand", []string{"--profile", "dvc", "stages", "not-a-url"}, true},
		{"last", []string{"info", "not-a-url", "--profile"}, true},
		{"before another flag", []string{"info", "--profile", "--verbose", "not-a-url"}, true},
		{"=true", []string{"info", "--profile=true", "not-a-url"}, true},
		{"after --", []string{"info", "--", "--profile", "x"}, false},
		{"an AWS --profile", []string{"dashboard", "--profile", "lab"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ignoredFlagsEnv(t)
			dir := cpuProfileDir(t)
			stderr, err := runCommandLine(t, tc.args...)
			if err != nil {
				assert.NotContains(t, err.Error(), profileAliasRefusal, "%v", tc.args)
			}
			if tc.profile {
				assert.Len(t, cpuProfiles(t, dir), 1, "the switch turns on CPU profiling:\n%s", stderr)
			}
		})
	}
}

// TestProfileAlias_LineIsMains_3023: the check reads os.Args, the command
// line cobra parses when nothing calls SetArgs; so nothing in the CLI may.
func TestProfileAlias_LineIsMains_3023(t *testing.T) {
	files, err := filepath.Glob("*.go")
	require.NoError(t, err)
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		b, err := os.ReadFile(f)
		require.NoError(t, err)
		assert.NotContains(t, string(b), ".SetArgs(", "%s sets a command's arguments, so os.Args isn't the line it parses", f)
	}
}
