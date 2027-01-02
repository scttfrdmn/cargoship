package cmd

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// brokenConfig sets security.require_encryption and has a YAML syntax error
// further down, so a run that drops the file drops the encryption rule too.
const brokenConfig = "security:\n  require_encryption: true\nstorage:\n  kms_key_id: [alias/lab\n"

// unparseableConfigHome isolates HOME, the working directory, the budget store
// and AWS for a test of what a command does with the config file (#1349), and
// writes ~/.cargoship.yaml with text ("" writes none), with the format
// floor's line (floored, #3166). It returns the file's path.
func unparseableConfigHome(t *testing.T, text string) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("XDG_DATA_HOME", filepath.Join(home, "data"))
	t.Setenv("CARGOSHIP_BUDGET_STORE", filepath.Join(home, "budgets.json"))
	// A region, so no bucket-region lookup, and an endpoint nothing listens on:
	// a command that got past the config can't reach AWS.
	t.Setenv("AWS_REGION", "us-east-1")
	t.Setenv("AWS_ENDPOINT_URL", "http://127.0.0.1:1")
	t.Chdir(t.TempDir())
	path := filepath.Join(home, ".cargoship.yaml")
	if text != "" {
		require.NoError(t, os.WriteFile(path, []byte(floored(text)), 0o600))
	}
	return path
}

// runRoot runs `cargoship ARGS...` through the root command, as main does, and
// returns the error and what it wrote.
func runRoot(t *testing.T, args ...string) (string, error) {
	t.Helper()
	var out bytes.Buffer
	var err error
	captureStdout(t, func() {
		root := NewRootCmd(&out)
		root.SetArgs(args)
		root.SetOut(&out)
		root.SetErr(&out)
		err = root.Execute()
	})
	return out.String(), err
}

// TestUnparseableConfig_RefusesTheRun pins #1349: a config file that exists but
// can't be parsed was reported with a warning and then ignored, so every key in
// it was dropped for the run, security.require_encryption,
// storage.kms_key_id and cost_control.budget_store_location among them. Every
// command that reads the config now refuses to run, exit 2, naming the file
// and the parse error.
func TestUnparseableConfig_RefusesTheRun(t *testing.T) {
	src := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(src, "a.txt"), []byte("cargoship-test\n"), 0o600))

	for _, tc := range []struct {
		name string
		args []string
	}{
		{"upload", []string{"upload", src, "s3://b/p", "--quiet"}},
		{"sync", []string{"sync", src, "s3://b/p", "--quiet"}},
		{"ghostship run", []string{"ghostship", "run", src, "s3://b/p", "--writer-id", "w1", "--once"}},
		{"budget list", []string{"budget", "list"}},
		{"cost projects", []string{"cost", "projects"}},
		{"restore", []string{"restore", "s3://b/p/uploads/u1", t.TempDir(), "--all"}},
		{"estimate", []string{"estimate", src}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := unparseableConfigHome(t, brokenConfig)
			out, err := runRoot(t, tc.args...)
			require.Error(t, err, "%s must refuse to run with a config file it can't parse: %s", tc.name, out)
			assert.Equal(t, ExitUsage, ExitCode(err), "%s: %v", tc.name, err)
			assert.Contains(t, err.Error(), path, "the error must name the file")
			assert.Contains(t, err.Error(), "yaml:", "the error must give the parse error")
		})
	}
}

// TestUnparseableConfig_MissingFileIsDefaults: with no config file at all, a
// command runs on its defaults, as before (#1349).
func TestUnparseableConfig_MissingFileIsDefaults(t *testing.T) {
	path := unparseableConfigHome(t, "")
	require.NoFileExists(t, path)
	_, err := runRoot(t, "budget", "list")
	require.NoError(t, err, "a missing config file is not an error")
}

// TestUnparseableConfig_ConfigCommandStillRuns: `config --validate` must still
// run, so the file can be found and fixed, and it reports the parse error
// (#1349).
func TestUnparseableConfig_ConfigCommandStillRuns(t *testing.T) {
	path := unparseableConfigHome(t, brokenConfig)
	out, err := runRoot(t, "config", "--validate")
	require.Error(t, err, "an invalid config doesn't validate")
	assert.NotContains(t, err.Error(), "refusing to run", "config --validate is how the file gets fixed; it must not be refused")
	assert.Contains(t, err.Error()+out, path)

	for _, args := range [][]string{{"help"}, {"completion", "bash"}, {"--help"}, {}} {
		_, err := runRoot(t, args...)
		assert.NoError(t, err, "cargoship %v must still run", args)
	}
}
