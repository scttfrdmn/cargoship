package cmd

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestUnreadConfigKeys_RefusedByEveryCommand_3171 pins #3171: a key the
// config file sets that CargoShip doesn't read is refused by every command,
// exit 2, naming the key, its line and the file, before any request or
// write. Before, each run named it on stderr and went on; a budget was
// refused only by the budget-checked commands, and not with --ignore-budget,
// and a security policy only by the writers.
func TestUnreadConfigKeys_RefusedByEveryCommand_3171(t *testing.T) {
	for _, tc := range []struct {
		name string
		yaml string
		key  string
		args func(src string) []string
	}{
		{"a section nothing reads, on upload", "aws:\n  region: us-east-1\nlogging:\n  level: info\n", "logging.level",
			func(src string) []string { return []string{"upload", src, "s3://b/p", "--ignore-budget"} }},
		{"a misspelled aws key, on list", "aws:\n  regoin: us-east-1\n", "aws.regoin",
			func(string) []string { return []string{"list", "s3://b/p"} }},
		{"a misspelled magika key, on upload", "magika:\n  enabeld: true\n", "magika.enabeld",
			func(src string) []string { return []string{"upload", src, "s3://b/p", "--ignore-budget"} }},
		{"a budget, with --ignore-budget", "cost_control:\n  max_budget: 100\n", "cost_control.max_budget",
			func(src string) []string { return []string{"upload", src, "s3://b/p", "--ignore-budget"} }},
		{"a security policy, on a command that writes nothing", "security:\n  allowed_regions: [us-east-1]\n",
			"security.allowed_regions", func(string) []string { return []string{"list", "s3://b/p"} }},
		{"the six-class list an older setup wrote", "security:\n  allowed_storage_classes: [STANDARD, STANDARD_IA, " +
			"ONEZONE_IA, INTELLIGENT_TIERING, GLACIER, DEEP_ARCHIVE]\n", "security.allowed_storage_classes",
			func(src string) []string { return []string{"upload", src, "s3://b/p", "--ignore-budget"} }},
		{"an old discount key", "cost_control:\n  pricing:\n    global_discount: 5\n",
			"cost_control.pricing.global_discount", func(string) []string { return []string{"list", "s3://b/p"} }},
		{"a key of another section merged in", "base: &b\n  region: us-east-1\naws:\n  <<: *b\nsecurity:\n  <<: *b\n",
			"security.region", func(string) []string { return []string{"list", "s3://b/p"} }},
		// #3171 review: a misspelled section's require_encryption, which a
		// read key aliased, and a key whose name holds a dot each read as
		// accepted, and the upload ran with no KMS key required.
		{"a misspelled section a read key aliases, on upload",
			"securty:\n  require_encryption: &t true\nstorage:\n  sse_encryption: *t\n", "securty.require_encryption",
			func(src string) []string { return []string{"upload", src, "s3://b/p", "--ignore-budget"} }},
		{"a key whose name holds a dot, on upload", "security:\n  \"require_encryption.enabled\": true\n",
			`security."require_encryption.enabled"`,
			func(src string) []string { return []string{"upload", src, "s3://b/p", "--ignore-budget"} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := configHome(t, tc.yaml)
			src := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(src, "f.txt"), []byte("x"), 0o600))
			t.Setenv("CARGOSHIP_BUDGET_STORE", filepath.Join(t.TempDir(), "budgets.json"))
			home, err := os.UserHomeDir()
			require.NoError(t, err)
			file := filepath.Join(home, ".cargoship.yaml")

			out, err := runRootAll(t, tc.args(src)...)
			require.Error(t, err, out)
			assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
			assert.Contains(t, err.Error(), tc.key+" (line", "the refusal names the key and its line")
			assert.Contains(t, err.Error(), file, "the refusal names the file")
			assert.Empty(t, fake.seen(), "refused before any request")
			assert.NotContains(t, out, "doesn't read, so they have no effect", "refused, not warned of")
			assert.NotContains(t, err.Error(), "move it aside", "the way on is said once")
			assert.Regexp(t, `remove (it|each)`, err.Error(), "the refusal says the way on")
		})
	}
}

// TestUnreadConfigKeys_RefusedByTheConfigReaders_3171: config --validate and
// --show, which run with a file the other commands refuse, refuse one with
// a key CargoShip doesn't read, exit 2, as they refuse any other file the
// commands refuse; and setup writes nothing over it.
func TestUnreadConfigKeys_RefusedByTheConfigReaders_3171(t *testing.T) {
	const text = "aws:\n  region: us-east-1\nupload:\n  max_concurrency: 4\n"
	for _, args := range [][]string{{"config", "--validate"}, {"config", "--show"}, {"setup", "--non-interactive", "--force"}} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			stubSetupAWS(t)
			configHome(t, text)
			home, err := os.UserHomeDir()
			require.NoError(t, err)
			file := filepath.Join(home, ".cargoship.yaml")
			before, err := os.ReadFile(file)
			require.NoError(t, err)

			out, err := runRootAll(t, args...)
			require.Error(t, err, out)
			assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
			assert.Contains(t, err.Error(), "upload.max_concurrency (line")
			assert.NotContains(t, err.Error(), "opens it", "the way on is said once")
			assert.NotContains(t, err.Error(), "move it aside", "the way on is said once")
			after, err := os.ReadFile(file)
			require.NoError(t, err)
			assert.Equal(t, string(before), string(after), "the file was written")
		})
	}
}
