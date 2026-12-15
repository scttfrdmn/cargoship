package cmd

import (
	"encoding/json"
	"testing"

	"github.com/spf13/pflag"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestUploadJSON_ErrorsBeforeTheRunPrintTheErrorObject pins #2320: upload
// --json and sync --json printed nothing on stdout for an error raised before
// the run, a wrong argument count or a config file that can't be read, though
// the help says a failure prints {"error", "exit_code"}. They print it now. A
// command line that can't be parsed, as one with an unknown flag, still prints
// only to stderr, as the help says now: the flags after the one that can't be
// parsed are unread, --json among them.
func TestUploadJSON_ErrorsBeforeTheRunPrintTheErrorObject(t *testing.T) {
	for _, tc := range []struct {
		name   string
		config string
		args   []string
		want   string // in the error; "" for no JSON object on stdout
	}{
		{name: "upload, one argument", args: []string{"upload", "--json", "./src"}, want: "accepts 2 arg(s)"},
		{name: "sync, three arguments", args: []string{"sync", "./src", "s3://b/p", "extra", "--json"}, want: "accepts 2 arg(s)"},
		{name: "upload, an unreadable config", config: brokenConfig,
			args: []string{"upload", "./src", "s3://b/p", "--json"}, want: ".cargoship.yaml"},
		{name: "sync, an unreadable config", config: brokenConfig,
			args: []string{"sync", "./src", "s3://b/p", "--json"}, want: ".cargoship.yaml"},
		{name: "upload, an unknown --context", args: []string{"upload", "./src", "s3://b/p", "--json", "--context", "bogus"},
			want: "bogus"},
		// #2320 review: the root's pre-run exited 2 itself (checkErr), so
		// these printed no object either, and ran no deferred cleanup.
		{name: "upload, a --memory-limit that isn't a size", args: []string{"upload", "./src", "s3://b/p", "--json",
			"--memory-limit", "bogus"}, want: "--memory-limit"},
		{name: "sync, --pprof on a public address", args: []string{"sync", "./src", "s3://b/p", "--json",
			"--pprof", "--pprof-addr", "0.0.0.0:6060"}, want: "refusing to start runtime profiler"},
		{name: "without --json", args: []string{"upload", "./src"}},
		{name: "an unknown flag", args: []string{"upload", "--json", "--bogus", "./src", "s3://b/p"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			unparseableConfigHome(t, tc.config)
			stdout, stderr, err := runRootSplit(t, tc.args...)
			require.Error(t, err)
			assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
			if tc.want == "" {
				assert.Empty(t, stdout, "stderr:\n%s", stderr)
				return
			}
			var got uploadErrorResult
			require.NoError(t, json.Unmarshal([]byte(stdout), &got), "stdout is not one JSON object:\n%s\nstderr:\n%s", stdout, stderr)
			assert.Equal(t, err.Error(), got.Error)
			assert.Contains(t, got.Error, tc.want)
			assert.Equal(t, ExitUsage, got.ExitCode)
			assert.Empty(t, got.UploadID)
		})
	}
}

// TestCreateUpload_WorkersHelpSaysTheCountIsAdaptive pins #2320: the help of
// create upload --workers said "(default 4)", but unset, each stage's count
// is chosen from the source's file count and size, and 4 only when the source
// can't be measured.
func TestCreateUpload_WorkersHelpSaysTheCountIsAdaptive(t *testing.T) {
	f := NewCreatePipelineCmd().Flags().Lookup("workers")
	require.NotNil(t, f)
	fs := pflag.NewFlagSet("create upload", pflag.ContinueOnError)
	fs.AddFlag(f)
	usage := fs.FlagUsages()
	assert.NotContains(t, usage, "(default 4)")
	assert.Contains(t, usage, "chosen from the source's file count and size")
	assert.Contains(t, usage, "(default adaptive)")
}
