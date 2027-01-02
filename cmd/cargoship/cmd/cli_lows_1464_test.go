package cmd

import (
	"bytes"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
	"github.com/scttfrdmn/cargoship/pkg/config"
)

// runRootAll runs the root command with args and returns everything it
// printed, on stdout, stderr and through cobra, and its error.
func runRootAll(t *testing.T, args ...string) (string, error) {
	t.Helper()
	var buf bytes.Buffer
	var err error
	var stdout string
	stderr := captureStderr(t, func() {
		stdout = captureStdout(t, func() {
			root := NewRootCmd(&buf)
			root.SetArgs(args)
			root.SetOut(&buf)
			root.SetErr(&buf)
			err = root.Execute()
		})
	})
	return stdout + stderr + buf.String(), err
}

// TestCostHistory_ReadsUploadHistoryLocation pins #1464:
// cost_control.upload_history_location was never read, though `cost
// history`'s help and its "disabled" message say to set it.
func TestCostHistory_ReadsUploadHistoryLocation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "history.json")
	configHome(t, "cost_control:\n  upload_history_location: "+path+"\n")
	t.Setenv(cost.UploadHistoryEnv, "")
	require.NoError(t, cost.NewUploadHistoryStore(path).Append(&cost.UploadOutcome{
		UploadID: "20261203-cargoshiptest", Timestamp: time.Now(), TotalBytes: 42, FileCount: 1,
	}))

	out, err := runRootAll(t, "cost", "history", "--json")
	require.NoError(t, err, out)
	assert.Contains(t, out, "20261203-cargoshiptest", "the configured history wasn't read:\n%s", out)

	_, err = config.LoadFileSettings("")
	require.NoError(t, err, "the key is read, so it isn't refused as unread")
}

// TestConfigFile_MagikaKeys pins #1464: a typo under magika: got no unread-key
// warning, because the whole section counted as read; and a value that
// wouldn't unmarshal turned detection off with no word. Since #3171 the typo
// is refused.
func TestConfigFile_MagikaKeys(t *testing.T) {
	t.Run("a typo is refused", func(t *testing.T) {
		configHome(t, "magika:\n  enabeld: true\n  batch_size: 50\n")
		_, err := config.LoadFileSettings("")
		require.ErrorContains(t, err, "magika.enabeld (line")
		assert.NotContains(t, err.Error(), "magika.batch_size")
	})
	for _, tt := range []struct{ name, yaml, want string }{
		{"a batch_size that isn't a number", "magika:\n  enabled: true\n  batch_size: lots\n", "batch_size"},
		{"a timeout that isn't a duration", "magika:\n  enabled: true\n  timeout: soon\n", "magika.timeout"},
	} {
		t.Run(tt.name+" refuses the run", func(t *testing.T) {
			configHome(t, tt.yaml)
			out, err := runRootAll(t, "profile", "list", "--dir", t.TempDir())
			require.Error(t, err, "magika was turned off without a word:\n%s", out)
			assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
			assert.Contains(t, err.Error(), tt.want)
		})
	}
}

// warnLine is a check line config --validate prints as a warning.
var warnLine = regexp.MustCompile(`(?m)^  ⚠️  `)

// TestConfigValidate_ReadsTheFileAndCountsWarnings pins #1464 and #1449:
// --validate-detailed on its own didn't load the file, so it reported
// "Region: Not set" for a file that sets one; --validate showed "✅ Default
// Bucket" for a key the same output lists as not read; and "⚠️ Chunk Size: Not
// set" was printed without being counted, so the summary said "Warnings: 0".
// Since #3171 a file that sets default_bucket or chunk_size, which no
// command reads, is refused, exit 2, with nothing ticked.
func TestConfigValidate_ReadsTheFileAndCountsWarnings(t *testing.T) {
	configHome(t, "aws:\n  region: eu-west-2\nstorage:\n  default_bucket: my-bucket\nupload:\n  chunk_size: \"\"\n")
	out, err := runRootAll(t, "config", "--validate")
	require.Error(t, err, out)
	assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
	assert.Contains(t, err.Error(), "storage.default_bucket (line 4) and upload.chunk_size (line 6) are not keys CargoShip reads")
	assert.NotContains(t, out, "✅", "a refused file has nothing ticked:\n%s", out)

	configHome(t, "aws:\n  region: eu-west-2\n")
	out, err = runRootAll(t, "config", "--validate")
	require.NoError(t, err, out)
	assert.Contains(t, out, "Region: eu-west-2")
	checks, _, _ := strings.Cut(out, "Validation Summary:")
	n := len(warnLine.FindAllString(checks, -1))
	assert.Contains(t, out, "Warnings: "+strconv.Itoa(n), "each ⚠️ check line is a counted warning:\n%s", out)

	// --validate-detailed reads the file too. Its AWS checks fail on the
	// test's fake endpoint, which is fine: the region is what's checked.
	out, _ = runRootAll(t, "config", "--validate-detailed")
	assert.Contains(t, out, "Region: eu-west-2", "--validate-detailed must read the file:\n%s", out)
}

// TestShorthandFlags_NotShadowed pins #1464: a command's own --verbose (or
// --trace) hid the root's, and with it the -v (-t) shorthand, so `info -v`
// failed with "unknown shorthand flag".
func TestShorthandFlags_NotShadowed(t *testing.T) {
	tests := []struct {
		path []string
		flag string
		name string
	}{
		{[]string{"download"}, "-v", "verbose"},
		{[]string{"info"}, "-v", "verbose"},
		{[]string{"list"}, "-v", "verbose"},
		{[]string{"verify"}, "-v", "verbose"},
		{[]string{"profile", "collect"}, "-t", "trace"},
	}
	for _, tt := range tests {
		t.Run(strings.Join(tt.path, " ")+" "+tt.flag, func(t *testing.T) {
			root := NewRootCmd(&bytes.Buffer{})
			c, _, err := root.Find(tt.path)
			require.NoError(t, err)
			require.NoError(t, c.ParseFlags([]string{tt.flag}))
			assert.Equal(t, "true", c.Flags().Lookup(tt.name).Value.String())
		})
	}
}

// TestHelpMatchesBehaviour pins #1464: the cost benchmark-compare examples
// used --size, which isn't one of its flags, so each example exited 2;
// download's --shard-ids help said IDs run 0-7; and cost estimate's help
// offered --operation download, which always failed.
func TestHelpMatchesBehaviour(t *testing.T) {
	root := NewRootCmd(&bytes.Buffer{})
	bc, _, err := root.Find([]string{"cost", "benchmark-compare"})
	require.NoError(t, err)
	assert.NotRegexp(t, `--size\s`, bc.Long, "benchmark-compare's flag is --size-gb")

	dl, _, err := root.Find([]string{"download"})
	require.NoError(t, err)
	assert.NotContains(t, dl.Flags().Lookup("shard-ids").Usage, "0-7")

	ce, _, err := root.Find([]string{"cost", "estimate"})
	require.NoError(t, err)
	assert.NotContains(t, ce.Flags().Lookup("operation").Usage, "download")
}

// TestDependentAndInvalidValuesAreRefused pins #1464: each of these was
// accepted and then ignored. They're usage errors now, raised before any AWS
// call.
func TestDependentAndInvalidValuesAreRefused(t *testing.T) {
	src := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(src, "a.txt"), []byte("cargoship-test\n"), 0o600))
	tests := []struct {
		name string
		args []string
		want string
	}{
		{"upload --fail-on without --check-access",
			[]string{"upload", src, "s3://b/p", "--ignore-budget", "--fail-on", "warn"}, "--fail-on applies only with --check-access"},
		{"upload --tier-max without --auto-tier",
			[]string{"upload", src, "s3://b/p", "--ignore-budget", "--tier-max", "GLACIER"}, "--tier-max applies only with --auto-tier"},
		{"upload --tier-cold-days without --auto-tier",
			[]string{"upload", src, "s3://b/p", "--ignore-budget", "--tier-cold-days", "60"}, "--tier-cold-days applies only with --auto-tier"},
		{"create upload --network-profile bogus",
			[]string{"create", "upload", src, "--bucket", "b", "--network-profile", "bogus"}, `--network-profile "bogus"`},
		{"create upload --shards -3",
			[]string{"create", "upload", src, "--bucket", "b", "--shards", "-3"}, "--shards"},
		{"scuttle --bucket ''", // cobra's required-flag check passes an empty value
			[]string{"scuttle", "--bucket", ""}, "--bucket is required"},
		{"resume clean --completed --older-than",
			[]string{"resume", "clean", "--completed", "--older-than", "1h"}, "--completed and --older-than"},
		{"cost report --period in compliance mode",
			[]string{"cost", "report", "--format", "compliance", "--budget", "p", "--grant", "g", "--period", "week"},
			"--period applies only to the standard report"},
		{"cost report --text without compliance",
			[]string{"cost", "report", "--text"}, "--text applies only to a compliance report"},
		{"cost report --grant without compliance",
			[]string{"cost", "report", "--grant", "NSF-1"}, "--grant applies only to a compliance report"},
		{"--context bogus",
			[]string{"--context", "bogus", "profile", "list", "--dir", src}, `--context "bogus" is not a context`},
		{"cost estimate --operation download",
			[]string{"cost", "estimate", "--size", "1GB", "--operation", "download"}, `--operation "download"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			configHome(t, "") // a fake S3 endpoint, so nothing reaches AWS
			out, err := runRootAll(t, tt.args...)
			require.Error(t, err, out)
			assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
			assert.Contains(t, err.Error(), tt.want)
		})
	}
}

// TestDashboard_RefusesAnUnknownView pins #1464: `dashboard --view bogus`
// opened the overview. It's refused before the TUI starts.
func TestDashboard_RefusesAnUnknownView(t *testing.T) {
	c := NewDashboardCmd()
	require.NotNil(t, c.PreRunE, "nothing checks --view before the TUI starts")
	for view, ok := range map[string]bool{"bogus": false, "overview": true, "costs": true, "fleet": true} {
		require.NoError(t, c.Flags().Set("view", view))
		err := c.PreRunE(c, nil)
		if ok {
			assert.NoError(t, err, view)
			continue
		}
		require.Error(t, err, view)
		assert.Equal(t, ExitUsage, ExitCode(err))
		assert.Contains(t, err.Error(), `--view "bogus"`)
	}
	// A negative --refresh ran at the 5s default.
	require.NoError(t, c.Flags().Set("view", "overview"))
	require.NoError(t, c.Flags().Set("refresh", "-1s"))
	err := c.PreRunE(c, nil)
	require.Error(t, err)
	assert.Equal(t, ExitUsage, ExitCode(err))
	assert.Contains(t, err.Error(), "--refresh")
}

// TestWindowsFallbacks pins two Windows-only paths of #1464, found by code
// reading: config --edit tried only Unix editors, so it failed on a stock
// Windows, and the credentials preflight printed "uid -1" and suggested
// 'chown -1:-1', since os.Getuid is -1 there.
func TestWindowsFallbacks(t *testing.T) {
	assert.Equal(t, "notepad", fallbackEditors("windows")[0])
	assert.NotContains(t, fallbackEditors("linux"), "notepad")

	path := filepath.Join(t.TempDir(), "credentials")
	require.NoError(t, os.WriteFile(path, []byte("[default]\n"), 0o600))
	fi, err := os.Stat(path)
	require.NoError(t, err)
	msg := unreadableCredentialsError(path, fi, -1, -1).Error()
	assert.NotContains(t, msg, "-1")
	assert.NotContains(t, msg, "chown")
	assert.Contains(t, msg, path)
	unix := unreadableCredentialsError(path, fi, 1000, 1000).Error()
	assert.Contains(t, unix, "chown 1000:1000 aws-credentials")
}

// TestFailureReports_GoToStderr pins #1464: upload's and create upload's
// failure reports were written with cmd.OutOrStderr(), which is stdout once
// the root has an out writer, as it does in main. create upload's report also
// listed shards 0-7 whatever the upload's shard count. Both now go to the
// error writer, and the report lists the upload's own shards.
func TestFailureReports_GoToStderr(t *testing.T) {
	src := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(src, "a.txt"), []byte("cargoship-test failure report\n"), 0o600))
	for _, tt := range []struct {
		name string
		args []string
	}{
		{"upload", []string{"upload", src, "s3://b/p", "--ignore-budget", "--direct-upload=false", "--shard-count", "2"}},
		{"create upload", []string{"create", "upload", src, "--bucket", "b", "--shards", "2", "--progress-format", "text"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			configHome(t, "") // every write is refused with 403
			var out, errOut bytes.Buffer
			var err error
			stdout := captureStdout(t, func() {
				root := NewRootCmd(&out)
				root.SetArgs(tt.args)
				root.SetOut(&out)
				root.SetErr(&errOut)
				err = root.Execute()
			})
			require.Error(t, err, stdout+out.String())
			assert.Contains(t, errOut.String(), "Upload failed", "the failure report must be on stderr")
			assert.NotContains(t, stdout+out.String(), "Upload failed", "the failure report went to stdout")
			assert.NotContains(t, stdout+out.String()+errOut.String(), "(shard-2)", "a 2-shard upload has shards 0 and 1")
		})
	}
}
