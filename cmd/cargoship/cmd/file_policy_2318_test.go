package cmd

import (
	"os"
	"path/filepath"
	"regexp"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// filePolicyConfigs are config files that set a security policy key CargoShip
// doesn't enforce, by the key each sets (#2318).
var filePolicyConfigs = []struct{ key, yaml string }{
	{"security.allowed_regions", "security:\n  allowed_regions: [eu-north-1]\n"},
	{"security.allowed_storage_classes", "security:\n  allowed_storage_classes: [STANDARD_IA]\n"},
	{"security.blocked_extensions", "security:\n  blocked_extensions: [.exe, .tmp]\n"},
	{"security.max_file_size", "security:\n  max_file_size: 10GB\n"},
}

// writerArgs are the commands that refuse a file budget (#1694, #2217): each
// writes, so each refuses a security policy it doesn't enforce too.
func writerArgs(t *testing.T) []struct {
	name, action string
	args         []string
} {
	t.Helper()
	src := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(src, "a.txt"), []byte("cargoship-test policy\n"), 0o600))
	return []struct {
		name, action string
		args         []string
	}{
		{"upload", "upload", []string{"upload", src, "s3://b/p", "--quiet"}},
		{"sync", "sync", []string{"sync", src, "s3://b/p", "--quiet"}},
		{"resume", "resume", []string{"resume", saveUnencryptedState(t)}},
		{"create upload", "upload", []string{"create", "upload", src, "--bucket", "b", "--quiet"}},
		{"migrate", "migrate", []string{"migrate", "s3://b/legacy/a.tar.zst", "s3://b/mig", "--quiet"}},
		{"ghostship run", "run", []string{"ghostship", "run", src, "s3://b/p", "--writer-id", "w1", "--once"}},
	}
}

// TestWriters_RefuseSecurityPolicyKeysTheyDontEnforce pins #2318:
// security.allowed_regions, allowed_storage_classes, blocked_extensions and
// max_file_size read as policy, but nothing enforces them, and a run that set
// them got only the warning of keys nothing reads, then wrote and exited 0.
// Each writer refused them (#2318), and since #3171 every command does, as
// keys CargoShip doesn't read: exit 2, naming the key and the file, before
// any AWS call (the endpoint is dead, so a command that got past the check
// fails differently). --ignore-budget doesn't skip the refusal.
func TestWriters_RefuseSecurityPolicyKeysTheyDontEnforce(t *testing.T) {
	for _, c := range filePolicyConfigs {
		for _, ignore := range []bool{false, true} {
			name := c.key
			if ignore {
				name += ", --ignore-budget"
			}
			t.Run(name, func(t *testing.T) {
				path := unparseableConfigHome(t, c.yaml)
				for _, w := range writerArgs(t) {
					args := w.args
					if ignore {
						args = append(args, "--ignore-budget")
					}
					out, err := runRoot(t, args...)
					if !assert.Error(t, err, "%s must refuse while the file sets %s: %s", w.name, c.key, out) {
						continue
					}
					assert.Equal(t, ExitUsage, ExitCode(err), "%s: %v", w.name, err)
					for _, want := range []string{"refusing to run", path, c.key + " (line", "is not a key CargoShip reads"} {
						assert.Contains(t, err.Error(), want, w.name)
					}
					assert.NotContains(t, err.Error(), "--ignore-budget", "%s: --ignore-budget doesn't skip it", w.name)
				}
			})
		}
	}
}

// TestReadOnlyCommands_RefuseSecurityPolicyKeys: a command that writes
// nothing ran with the policy keys, as they concern writes (#2318). Since
// #3171 it refuses them too, exit 2, as a key CargoShip doesn't read; config
// --show and --validate among them.
func TestReadOnlyCommands_RefuseSecurityPolicyKeys(t *testing.T) {
	var all string
	for _, c := range filePolicyConfigs {
		all += c.yaml[len("security:\n"):]
	}
	unparseableConfigHome(t, "security:\n"+all)
	for _, args := range [][]string{
		{"list", "s3://b/p/uploads/20261214-0123456789abcdef"},
		{"verify", "s3://b/p/uploads/20261214-0123456789abcdef"},
		{"restore", "s3://b/p/uploads/20261214-0123456789abcdef", t.TempDir(), "--all"},
		{"budget", "status", "--global"},
		{"resume", "list"},
		{"config", "--show"},
		{"config", "--validate"},
		{"sync", t.TempDir(), "s3://b/p", "--dry-run"},
	} {
		out, err := runRootAll(t, args...)
		require.Error(t, err, "%v ran: %s", args, out)
		assert.Equal(t, ExitUsage, ExitCode(err), "%v: %v", args, err)
		for _, c := range filePolicyConfigs {
			assert.Contains(t, err.Error(), c.key+" (line", "%v", args)
		}
	}
}

// TestConfigValidate_RefusesWhatTheWritersRefuse pins #2330: config
// --validate passed a file every writer refuses. A budget under cost_control
// (#1694) and a security policy key nothing enforces (#2318) were each one
// warning, then "Configuration is valid!", exit 0, and a key only not read
// stayed a warning. Since #3171 each is refused, exit 2, naming the key.
func TestConfigValidate_RefusesWhatTheWritersRefuse(t *testing.T) {
	for _, c := range append(append([]struct{ key, yaml string }{}, fileBudgetConfigs...), append(filePolicyConfigs,
		struct{ key, yaml string }{"upload.max_concurrency", "upload:\n  max_concurrency: 4\n"},
		struct{ key, yaml string }{"cost_control.auto_optimize", "cost_control:\n  auto_optimize: true\n"})...) {
		for _, explicit := range []bool{false, true} {
			name := c.key
			if explicit {
				name += ", --file"
			}
			t.Run(name, func(t *testing.T) {
				path := unparseableConfigHome(t, c.yaml)
				args := []string{"config", "--validate"}
				if explicit {
					other := filepath.Join(t.TempDir(), "team.yaml")
					require.NoError(t, os.Rename(path, other))
					args = append(args, "--file", other)
				}
				out, err := runRootAll(t, args...)
				require.Error(t, err, "config --validate must fail a file the commands refuse: %s", out)
				assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
				assert.NotContains(t, out, "Configuration is valid")
				assert.Contains(t, out, "❌ Errors:")
				assert.Regexp(t, `• .*`+regexp.QuoteMeta(c.key)+` \(line`, out)
			})
		}
	}
}

// TestConfigValidate_RefusesWhatTheWritersRefuse_Settings pins the #2318
// review's second point: config --validate passed two files that every
// writer refuses with exit 2. Each is an error now, exit 2, with the writers'
// own message: security.require_encryption beside storage.sse_encryption:
// false, and a relative cost_control.budget_store_location (unless
// CARGOSHIP_BUDGET_STORE overrides it, when it is a warning).
func TestConfigValidate_RefusesWhatTheWritersRefuse_Settings(t *testing.T) {
	t.Run("require_encryption with sse_encryption false", func(t *testing.T) {
		path := unparseableConfigHome(t, "security:\n  require_encryption: true\nstorage:\n  sse_encryption: false\n")
		want := path + " sets security.require_encryption and also storage.sse_encryption: false; remove one of them"
		_, err := runRoot(t, writerArgs(t)[0].args...)
		require.Error(t, err)
		assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
		assert.ErrorContains(t, err, want, "the writers' message")

		out, err := runRootAll(t, "config", "--validate")
		require.Error(t, err, out)
		assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
		assert.NotContains(t, out, "Configuration is valid")
		assert.Contains(t, out, "• "+want)
	})
	t.Run("a relative budget_store_location", func(t *testing.T) {
		path := unparseableConfigHome(t, "cost_control:\n  budget_store_location: budgets.json\n")
		t.Setenv(budgetStoreEnv, "")
		want := budgetStoreConfigKey + " in " + path + ": \"budgets.json\" is a relative path; use an absolute path, " +
			"~/path or s3://bucket/prefix"
		// The writers resolve the store after their first request; budget
		// status resolves it as they do (gateBudgetStore), before any.
		_, err := runRoot(t, "budget", "status", "--global")
		require.Error(t, err)
		assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
		assert.ErrorContains(t, err, want, "the budget-checked commands' message")

		out, err := runRootAll(t, "config", "--validate")
		require.Error(t, err, out)
		assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
		assert.Contains(t, out, "• "+want)

		t.Setenv(budgetStoreEnv, filepath.Join(t.TempDir(), "budgets.json"))
		out, err = runRootAll(t, "config", "--validate")
		require.NoError(t, err, "with %s set, the writers use it, and validate warns: %s", budgetStoreEnv, out)
		assert.Contains(t, out, want+" ("+budgetStoreEnv+" is set")
	})
}
