package cmd

import (
	"io"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestRemovedFlags_3171 pins #3171 part 2: each flag that was deprecated,
// or had no effect, is gone. Passing one is cobra's unknown-flag usage
// error, exit 2, and the command doesn't run. Each used to be accepted,
// with a deprecation notice or none.
func TestRemovedFlags_3171(t *testing.T) {
	const upload = "s3://b/p/uploads/u1"
	for _, tc := range []struct {
		name string
		args func(src, dest string) []string
		flag string
	}{
		// The root's --profile was --cpu-profile's deprecated alias (#2722).
		// On a command with no AWS --profile, the word after it became an
		// argument (#3023): download into ./prod, or upload ./prod.
		{"root --profile, last", func(string, string) []string { return []string{"info", upload, "--profile"} }, "profile"},
		{"root --profile, before a word", func(string, string) []string {
			return []string{"download", upload, "--profile", "prod"}
		}, "profile"},
		{"root --profile, on create upload", func(src, _ string) []string {
			return []string{"create", "upload", src, "--bucket", "b", "--prefix", "p", "--profile", "prod"}
		}, "profile"},
		{"root --profile, on verify", func(string, string) []string {
			return []string{"verify", upload, "--profile", "prod"}
		}, "profile"},
		{"root --profile, on browse", func(string, string) []string {
			return []string{"browse", upload, "--profile", "prod"}
		}, "profile"},
		{"root --profile, on dvc export", func(string, string) []string {
			return []string{"dvc", "export", upload, "--profile", "prod"}
		}, "profile"},
		{"upload --bucket", func(src, _ string) []string {
			return []string{"upload", src, "s3://b/p", "--bucket", "b"}
		}, "bucket"},
		{"upload --interactive", func(src, _ string) []string {
			return []string{"upload", src, "s3://b/p", "--interactive"}
		}, "interactive"},
		{"upload --disable-staging", func(src, _ string) []string {
			return []string{"upload", src, "s3://b/p", "--disable-staging"}
		}, "disable-staging"},
		{"upload --dvc-cache-dir", func(src, _ string) []string {
			return []string{"upload", src, "s3://b/p", "--generate-dvc-files", "--dvc-cache-dir", "cache"}
		}, "dvc-cache-dir"},
		{"dvc export --cache-dir", func(_, dest string) []string {
			return []string{"dvc", "export", upload, dest, "--cache-dir", "cache"}
		}, "cache-dir"},
		{"delete --force", func(string, string) []string { return []string{"delete", upload, "--force"} }, "force"},
		{"estimate --real-time-pricing", func(src, _ string) []string {
			return []string{"estimate", src, "--real-time-pricing"}
		}, "real-time-pricing"},
		{"estimate --real-time-pricing=false", func(src, _ string) []string {
			return []string{"estimate", src, "--real-time-pricing=false"}
		}, "real-time-pricing"},
		{"create upload --http2-max-streams", func(src, _ string) []string {
			return []string{"create", "upload", src, "--bucket", "b", "--http2-max-streams", "100"}
		}, "http2-max-streams"},
		{"create upload --skip-existing", func(src, _ string) []string {
			return []string{"create", "upload", src, "--bucket", "b", "--resume", "--skip-existing"}
		}, "skip-existing"},
		{"restore --cache-gb", func(_, dest string) []string {
			return []string{"restore", upload, dest, "--cache-gb", "5"}
		}, "cache-gb"},
		{"browse --cache-gb", func(_, dest string) []string {
			return []string{"browse", upload, dest, "--cache-gb", "5"}
		}, "cache-gb"},
		{"restore jobs download --cache-gb", func(string, string) []string {
			return []string{"restore", "jobs", "download", "job-1", "--cache-gb", "5"}
		}, "cache-gb"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := ignoredFlagsEnv(t)
			dir := cpuProfileDir(t)
			t.Chdir(t.TempDir())
			args := tc.args(src, t.TempDir())
			out, err := runRootAll(t, args...)
			require.Error(t, err, "%v ran:\n%s", args, out)
			assert.Contains(t, err.Error(), "unknown flag: --"+tc.flag)
			assert.Equal(t, ExitUsage, ExitCode(err), "a usage error, exit 2: %v", err)
			assert.Empty(t, cpuProfiles(t, dir), "a refused run started a CPU profile")
			assert.NoDirExists(t, "prod", "a refused download wrote into ./prod")
		})
	}
}

// TestRemovedFlags_3171TransporterAliases: --transporter staging and
// adaptive uploaded exactly as basic (#1044), and were its deprecated
// aliases. Each is now an invalid --transporter, exit 2, before any AWS
// call; basic, optimized and none are what it takes.
func TestRemovedFlags_3171TransporterAliases(t *testing.T) {
	for _, tr := range []string{"staging", "adaptive"} {
		t.Run(tr, func(t *testing.T) {
			src := ignoredFlagsEnv(t)
			out, err := runRootAll(t, "upload", src, "s3://b/p", "--transporter", tr)
			require.Error(t, err, out)
			assert.Contains(t, err.Error(), `invalid --transporter "`+tr+`" (must be basic, optimized or none)`)
			assert.Equal(t, ExitUsage, ExitCode(err), "a usage error, exit 2: %v", err)
			assert.NotContains(t, out, "deprecated")
		})
	}
}

// TestRemovedFlags_3171Help: no removed flag is left in a command's help,
// hidden or shown, and --transporter's help no longer names the aliases.
func TestRemovedFlags_3171Help(t *testing.T) {
	for _, tc := range []struct {
		cmd   []string
		flags []string
	}{
		{nil, []string{"profile"}},
		{[]string{"upload"}, []string{"bucket", "interactive", "disable-staging", "dvc-cache-dir"}},
		{[]string{"dvc", "export"}, []string{"cache-dir"}},
		{[]string{"delete"}, []string{"force"}},
		{[]string{"estimate"}, []string{"real-time-pricing"}},
		{[]string{"create", "upload"}, []string{"http2-max-streams", "skip-existing"}},
		{[]string{"restore"}, []string{"cache-gb"}},
		{[]string{"browse"}, []string{"cache-gb"}},
		{[]string{"restore", "jobs", "download"}, []string{"cache-gb"}},
	} {
		root := NewRootCmd(io.Discard)
		c, _, err := root.Find(tc.cmd)
		require.NoError(t, err, tc.cmd)
		for _, f := range tc.flags {
			assert.Nil(t, c.Flags().Lookup(f), "%s --%s", c.CommandPath(), f)
			assert.Nil(t, c.PersistentFlags().Lookup(f), "%s --%s", c.CommandPath(), f)
		}
	}
	root := NewRootCmd(io.Discard)
	up, _, err := root.Find([]string{"upload"})
	require.NoError(t, err)
	usage := up.Flags().Lookup("transporter").Usage
	assert.NotContains(t, usage, "staging")
	assert.NotContains(t, usage, "adaptive")
}
