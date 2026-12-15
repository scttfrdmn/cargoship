package cmd

import (
	"bytes"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/config"
)

// filePolicyConfigs are config files that set a security policy key CargoShip
// doesn't enforce, by the key each sets (#2318).
var filePolicyConfigs = []struct{ key, yaml string }{
	{"security.allowed_regions", "security:\n  allowed_regions: [eu-north-1]\n"},
	{"security.allowed_storage_classes", "security:\n  allowed_storage_classes: [STANDARD_IA]\n"},
	{"security.blocked_extensions", "security:\n  blocked_extensions: [.exe, .tmp]\n"},
	{"security.max_file_size", "security:\n  max_file_size: 10GB\n"},
}

// filePolicyRefusal is what the refusal says, whatever the command.
var filePolicyRefusal = []string{"CargoShip doesn't enforce it", "Remove it from the file"}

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
// Each writer now refuses, exit 2, naming the keys and saying to remove them,
// before any AWS call (the endpoint is dead, so a command that got past the
// check fails differently). They aren't budgets, so --ignore-budget doesn't
// skip the refusal.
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
					for _, want := range append([]string{"refusing to " + w.action, path, c.key}, filePolicyRefusal...) {
						assert.Contains(t, err.Error(), want, w.name)
					}
					assert.NotContains(t, err.Error(), "--ignore-budget", "%s: --ignore-budget doesn't skip it", w.name)
					if c.key == oldSetupPolicyKey { // not the list an older setup wrote, which is only warned about
						assert.Contains(t, err.Error(), "isn't the six-class default an older cargoship setup wrote", w.name)
					} else {
						assert.NotContains(t, err.Error(), "cargoship setup", w.name)
					}
				}
			})
		}
	}
}

// TestReadOnlyCommands_RunWithSecurityPolicyKeys: the policy keys concern
// writes, so a command that writes nothing isn't refused (#2318). Each gets
// past the config to the dead endpoint, or needs none.
func TestReadOnlyCommands_RunWithSecurityPolicyKeys(t *testing.T) {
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
		{"sync", t.TempDir(), "s3://b/p", "--dry-run"},
	} {
		out, err := runRootAll(t, args...)
		if err != nil {
			assert.NotEqual(t, ExitUsage, ExitCode(err), "%v: %v", args, err)
			assert.NotContains(t, err.Error(), "CargoShip doesn't enforce", "%v isn't refused", args)
		}
		assert.NotContains(t, out, "CargoShip doesn't enforce", "%v isn't refused", args)
	}
}

// TestConfigValidate_RefusesWhatTheWritersRefuse pins #2330: config
// --validate passed a file every writer refuses. A budget under cost_control
// (#1694) and a security policy key nothing enforces (#2318) were each one
// warning, then "Configuration is valid!", exit 0. Each is now an error,
// exit 2, naming the key; a key that is only not read is still a warning.
func TestConfigValidate_RefusesWhatTheWritersRefuse(t *testing.T) {
	for _, c := range append(append([]struct{ key, yaml string }{}, fileBudgetConfigs...), filePolicyConfigs...) {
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
				require.Error(t, err, "config --validate must fail a file the writers refuse: %s", out)
				assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
				assert.NotContains(t, out, "Configuration is valid")
				assert.Contains(t, out, "❌ Errors:")
				assert.Regexp(t, `• `+regexp.QuoteMeta(c.key)+`.* refuse`, out)
			})
		}
	}

	t.Run("a key nothing reads", func(t *testing.T) {
		unparseableConfigHome(t, "security:\n  require_encryption: false\nupload:\n  max_concurrency: 4\ncost_control:\n  auto_optimize: true\n")
		out, err := runRootAll(t, "config", "--validate")
		require.NoError(t, err, out)
		assert.Contains(t, out, "Configuration is valid")
		assert.Contains(t, out, "upload.max_concurrency is set, but CargoShip doesn't read it")
		assert.Contains(t, out, "cost_control.auto_optimize is set, but CargoShip doesn't read it")
	})
}

// oldSetupClasses is the security.allowed_storage_classes list cargoship
// setup wrote before v0.42.0, in the order it wrote it.
var oldSetupClasses = []string{"STANDARD", "STANDARD_IA", "ONEZONE_IA", "INTELLIGENT_TIERING", "GLACIER", "DEEP_ARCHIVE"}

// oldSetupFile is a config file's text as an older setup saved it, the
// whole Config, with classes for its security.allowed_storage_classes.
func oldSetupFile(classes ...string) string {
	return "aws:\n    region: us-east-1\nsecurity:\n    require_encryption: false\n    allowed_storage_classes:\n        - " +
		strings.Join(classes, "\n        - ") + "\n"
}

// TestOldSetupDefaultStorageClasses_AreWarnedNotRefused pins the #2318
// review's design change. Every config file cargoship setup saved before
// v0.42.0 (and config --show before v0.41.1) holds
// security.allowed_storage_classes with CargoShip's six-class default, which
// the user never chose. Refusing it refused every write from such a file
// after the upgrade, a fleet writer's cycles included. That list, in any
// order, is warned about instead: what it is, that nothing enforces it, and
// that it can be removed. A list with one class more or less is a list
// someone chose, and is still refused, as is a list the default plus a
// policy key nothing enforces.
func TestOldSetupDefaultStorageClasses_AreWarnedNotRefused(t *testing.T) {
	reordered := []string{"DEEP_ARCHIVE", "STANDARD", "GLACIER", "ONEZONE_IA", "STANDARD_IA", "INTELLIGENT_TIERING"}
	for _, tc := range []struct {
		name     string
		yaml     string
		defaults bool // the list is the old default
		refused  bool
	}{
		{"the default, as setup wrote it", oldSetupFile(oldSetupClasses...), true, false},
		{"the default, in another order", oldSetupFile(reordered...), true, false},
		{"the default less one class", oldSetupFile(oldSetupClasses[:5]...), false, true},
		{"the default plus one class", oldSetupFile(append(append([]string{}, oldSetupClasses...), "GLACIER_IR")...), false, true},
		{"the default with a class twice", oldSetupFile(append(append([]string{}, oldSetupClasses[:5]...), "STANDARD")...), false, true},
		{"the default, and a policy nothing enforces", oldSetupFile(reordered...) + "    max_file_size: 10GB\n", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := unparseableConfigHome(t, tc.yaml)
			for _, w := range writerArgs(t) {
				out, err := runRoot(t, w.args...)
				if tc.refused {
					if assert.Error(t, err, "%s must refuse: %s", w.name, out) {
						assert.Equal(t, ExitUsage, ExitCode(err), "%s: %v", w.name, err)
						assert.Contains(t, err.Error(), "CargoShip doesn't enforce", w.name)
					}
					continue
				}
				// Past the config, each fails at the dead endpoint, or on its
				// own arguments, but not for the list.
				if err != nil {
					assert.NotEqual(t, ExitUsage, ExitCode(err), "%s isn't refused for the default list: %v", w.name, err)
					assert.NotContains(t, err.Error(), "CargoShip doesn't enforce", w.name)
				}
			}

			s, err := config.ReadFileSettings(path)
			require.NoError(t, err)
			assert.Equal(t, tc.defaults, s.OldDefaultStorageClasses)
			var warned bytes.Buffer
			warnUnreadConfigKeys(&warned, s)
			out, err := runRootAll(t, "config", "--validate")
			if tc.refused {
				assert.Equal(t, tc.defaults, strings.Contains(warned.String(), "six-class default"), warned.String())
				if !tc.defaults {
					assert.Contains(t, out, "• security.allowed_storage_classes sets a security policy CargoShip doesn't enforce")
				}
				require.Error(t, err, out)
				assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
				assert.Contains(t, out, "❌ Errors:")
				return
			}
			assert.Equal(t, "Warning: "+path+" sets security.allowed_storage_classes to the six-class default that "+
				"cargoship setup before v0.42.0 (or config --show before v0.41.1) wrote into the file. Nothing enforces "+
				"it, so it has no effect, and it can be removed.\n", warned.String(),
				"said once, as what it is, not also among the keys nothing reads")
			require.NoError(t, err, "config --validate passes the default list, with a warning: %s", out)
			assert.Contains(t, out, "Configuration is valid")
			assert.Contains(t, out, "Warnings: 1")
			assert.Contains(t, out, "• "+path+" sets security.allowed_storage_classes to the six-class default")
		})
	}
}

// TestInertPolicyKeys_AreWarnedNotRefused pins the #2318 review's first
// point: a policy key set to a value that restricts nothing was refused like
// one that restricts something. No value, an empty list or mapping, and a
// max_file_size of 0 are warned about instead, once, as what they are, and
// config --validate counts each as a warning.
func TestInertPolicyKeys_AreWarnedNotRefused(t *testing.T) {
	for _, tc := range []struct{ name, yaml, key string }{
		{"no value", "security:\n  allowed_regions:\n", "security.allowed_regions"},
		{"null", "security:\n  blocked_extensions: null\n", "security.blocked_extensions"},
		{"an empty list", "security:\n  blocked_extensions: []\n", "security.blocked_extensions"},
		{"an empty mapping", "security:\n  allowed_storage_classes: {}\n", "security.allowed_storage_classes"},
		{"max_file_size with no value", "security:\n  max_file_size:\n", "security.max_file_size"},
		{"max_file_size 0", "security:\n  max_file_size: 0\n", "security.max_file_size"},
		{"max_file_size 0GB", "security:\n  max_file_size: 0GB\n", "security.max_file_size"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := unparseableConfigHome(t, tc.yaml)
			for _, w := range writerArgs(t) {
				out, err := runRoot(t, w.args...)
				if err != nil { // past the config, at the dead endpoint
					assert.NotEqual(t, ExitUsage, ExitCode(err), "%s isn't refused for %s: %v\n%s", w.name, tc.key, err, out)
					assert.NotContains(t, err.Error(), "CargoShip doesn't enforce", w.name)
				}
			}

			s, err := config.ReadFileSettings(path)
			require.NoError(t, err)
			var warned bytes.Buffer
			warnUnreadConfigKeys(&warned, s)
			assert.Equal(t, "Warning: "+path+" sets "+tc.key+" to no value that restricts anything (no value, an empty "+
				"list, or a size of 0). Nothing enforces it, so it has no effect, and it can be removed.\n", warned.String())

			out, err := runRootAll(t, "config", "--validate")
			require.NoError(t, err, "config --validate passes it, with a warning: %s", out)
			assert.Contains(t, out, "Configuration is valid")
			assert.Contains(t, out, "Warnings: 1")
			assert.Contains(t, out, "• "+path+" sets "+tc.key+" to no value that restricts anything")
		})
	}

	t.Run("beside a key that restricts something", func(t *testing.T) {
		unparseableConfigHome(t, "security:\n  allowed_regions: []\n  max_file_size: 0\n  blocked_extensions: [.exe]\n")
		out, err := runRoot(t, writerArgs(t)[0].args...)
		require.Error(t, err, out)
		assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
		assert.Contains(t, err.Error(), "sets security.blocked_extensions, but CargoShip doesn't enforce it")
		assert.NotContains(t, err.Error(), "allowed_regions", "the inert keys aren't refused")
		assert.NotContains(t, err.Error(), "max_file_size", "the inert keys aren't refused")
	})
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
