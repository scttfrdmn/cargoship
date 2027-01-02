package cmd

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
	"github.com/scttfrdmn/cargoship/pkg/config"
)

// validateAgreementConfigs are config files, each with whether the commands
// refuse it, exit 2 (#2616, #2618).
var validateAgreementConfigs = []struct {
	name, yaml string
	refused    bool
}{
	{"no keys", "aws:\n  region: us-east-1\n", false},
	// What every command refuses (refuseUnreadableConfig): #2616 item 1, a
	// magika.timeout that isn't above zero, passed config --validate.
	{"magika.timeout forever", "magika:\n  timeout: forever\n", true},
	{"magika.timeout 0s", "magika:\n  timeout: 0s\n", true},
	{"magika enabled, timeout 0s", "magika:\n  enabled: true\n  timeout: 0s\n", true},
	{"magika.enabled not a boolean", "magika:\n  enabled: [true]\n", true},
	// #2889: the magika booleans are read as the other boolean keys are. A
	// quoted "true" or a 1 turned detection on, and yes or off stopped every
	// command, exit 2.
	{"magika.enabled quoted true", "magika:\n  enabled: \"true\"\n", true},
	{"magika.enabled: 1", "magika:\n  enabled: 1\n", true},
	{"magika.include_scores quoted yes", "magika:\n  include_scores: \"yes\"\n", true},
	{"magika.enabled: yes", "magika:\n  enabled: yes\n", false},
	{"magika.enable_cache: off", "magika:\n  enable_cache: off\n", false},
	{"YAML syntax error", brokenConfig, true},
	{"quoted require_encryption", "security:\n  require_encryption: \"true\"\n", true},
	// #2616 item 2: YAML 1.1 booleans, which the commands read and enforce,
	// failed config --validate's own decode, exit 1.
	{"require_encryption: yes", "security:\n  require_encryption: yes\n", false},
	{"sse_encryption: off", "storage:\n  sse_encryption: off\n", false},
	{"require_encryption: on, sse_encryption: no", "security:\n  require_encryption: on\nstorage:\n  sse_encryption: no\n", true},
	// #2940: a tagged YAML 1.1 spelling, which the settings read, stopped
	// every command through viper's read of the file.
	{"require_encryption: !!bool on", "security:\n  require_encryption: !!bool on\n", false},
	{"magika.enabled: !!bool off", "magika:\n  enabled: !!bool off\n", false},
	// #2616 item 3: a batch_size the detector defaults.
	{"magika enabled, batch_size 0", "magika:\n  enabled: true\n  batch_size: 0\n", false},
	{"magika enabled, batch_size 50000", "magika:\n  enabled: true\n  batch_size: 50000\n", false},
	// Keys no command reads were warned about, whatever their value. Since
	// #3171 they are refused, whatever their value.
	{"upload.max_concurrency 0", "upload:\n  max_concurrency: 0\n", true},
	{"upload.max_concurrency not a number", "upload:\n  max_concurrency: lots\n", true},
	{"upload.chunk_size not a size", "upload:\n  chunk_size: big\n", true},
	{"logging.level unknown", "logging:\n  level: loud\n", true},
	{"metrics enabled with no namespace", "metrics:\n  enabled: true\n  namespace: \"\"\n", true},
	{"metrics.enabled: yes", "metrics:\n  enabled: yes\n", true},
	{"cargohold out of range", "cargohold:\n  shard_count: 0\n  compression_level: 99\n  shard_strategy: nope\n", true},
	{"upload not a mapping", "upload: 5\n", true},
	// What the writers refuse.
	{"default_storage_class not a class", "storage:\n  default_storage_class: FOO\n", true},
	{"default_storage_class lower case", "storage:\n  default_storage_class: standard_ia\n", false},
	{"a security policy", "security:\n  allowed_regions: [us-west-2]\n", true},
	{"a file budget", "cost_control:\n  max_monthly_budget: 500\n", true},
	// #2618: what cost history refuses.
	{"upload_history_location: True", "cost_control:\n  upload_history_location: True\n", false},
	{"upload_history_location: yes", "cost_control:\n  upload_history_location: yes\n", false},
	{"upload_history_location: false", "cost_control:\n  upload_history_location: false\n", false},
	{"upload_history_location relative", "cost_control:\n  upload_history_location: history.json\n", true},
	{"upload_history_location ~/", "cost_control:\n  upload_history_location: ~/history.json\n", false},
	// #3022: a key under cost_control.pricing that nothing reads. A
	// misspelled storage_classes made a discount apply to every class, and
	// config --validate said the file was valid.
	{"a discount's storage_class", "cost_control:\n  pricing:\n    discounts:\n      - {name: ppa, percent: 50, storage_class: [GLACIER]}\n", true},
	{"a price override's misspelled rate", "cost_control:\n  pricing:\n    price_overrides:\n      STANDARD: {storage_per_gb_mnth: 0.01}\n", true},
	{"egress_waiver.percnt", "cost_control:\n  pricing:\n    egress_waiver: {program: gdew, percnt: 40}\n", true},
	{"pricing.discount", "cost_control:\n  pricing:\n    discount:\n      - {name: edp, percent: 5}\n", true},
	// #3171: the old discount keys, and cargoship-cost's currency, are
	// refused as every key nothing reads is.
	{"an old discount key", "cost_control:\n  pricing:\n    global_discount: 0.15\n", true},
	{"pricing.currency", "cost_control:\n  pricing:\n    currency: USD\n", true},
}

// configRefused reports whether a run's err is a refusal of the config file:
// a usage error, exit 2, naming it.
func configRefused(t *testing.T, err error, path string) bool {
	t.Helper()
	return err != nil && ExitCode(err) == ExitUsage && strings.Contains(err.Error(), path)
}

// TestConfigValidate_AgreesWithTheCommands pins #2616 and #2618: config
// --validate decoded the file its own way, so it passed files every command
// refuses (a magika.timeout of 0s), failed with no report, exit 1, on
// booleans the commands read and enforce (require_encryption: yes), failed
// values the commands take (a magika.batch_size of 0, keys nothing reads,
// which every command refuses since #3171), and never checked a relative upload_history_location, which cost history
// refuses. Each file is run through config --validate, upload (a writer, with
// a KMS key so require_encryption is met, at a dead endpoint) and cost
// history, and config --validate must refuse it, exit 2, exactly when one of
// them does.
func TestConfigValidate_AgreesWithTheCommands(t *testing.T) {
	src := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(src, "a.txt"), []byte("cargoship-test agree\n"), 0o600))
	for _, c := range validateAgreementConfigs {
		t.Run(c.name, func(t *testing.T) {
			path := unparseableConfigHome(t, c.yaml)
			t.Setenv(cost.UploadHistoryEnv, "")

			out, err := runRootAll(t, "config", "--validate")
			validated := err == nil
			if validated {
				assert.Contains(t, out, "Configuration is valid", "a file that validates says so")
			} else {
				assert.Equal(t, ExitUsage, ExitCode(err), "a file config --validate refuses is refused as the commands refuse it, exit 2: %v\n%s", err, out)
				assert.NotContains(t, out, "Configuration is valid")
				assert.Contains(t, out, "❌", "the refusal is reported:\n%s", out)
			}

			uploadOut, uploadErr := runRoot(t, "upload", src, "s3://b/p", "--quiet", "--kms-key-id", "alias/agree")
			historyOut, historyErr := runRoot(t, "cost", "history")
			commandsRefused := configRefused(t, uploadErr, path) || configRefused(t, historyErr, path)

			assert.Equal(t, c.refused, commandsRefused, "the commands' verdict on the file:\nupload: %v\n%s\ncost history: %v\n%s",
				uploadErr, uploadOut, historyErr, historyOut)
			assert.Equal(t, commandsRefused, !validated,
				"config --validate must refuse the file exactly when a command does: --validate: %v\n%s\nupload: %v\ncost history: %v",
				err, out, uploadErr, historyErr)

			// #2616 review: and config --show and --edit agree with it. Each
			// takes a file every command reads, and --show refuses one none
			// does, exit 2, as --validate does. Both loaded the file with
			// LoadConfig, whose checks of keys no command reads failed them,
			// exit 1, on a value --validate warned of (a logging.level of
			// loud); --edit then didn't open the editor.
			read := config.CheckConfigFile(path) == nil
			assert.True(t, read || !validated, "a file --validate passes is one the commands read")
			for _, args := range [][]string{{"config", "--show"}, {"config", "--show", "--file", path}} {
				showOut, showErr := runRootAll(t, args...)
				if read {
					assert.NoError(t, showErr, "%v shows a file the commands read:\n%s", args, showOut)
				} else {
					assert.Equal(t, ExitUsage, ExitCode(showErr), "%v refuses a file the commands refuse, as --validate "+
						"does: %v\n%s", args, showErr, showOut)
				}
			}
			if editor := keptEditor(t); editor != "" {
				t.Setenv("EDITOR", editor)
				t.Setenv("VISUAL", "")
				editOut, editErr := runRootAll(t, "config", "--edit", "--file", path)
				assert.Equal(t, read, editErr == nil, "config --edit, which changes nothing here, takes the file "+
					"exactly when the commands read it: %v\n%s", editErr, editOut)
			}
		})
	}
}

// keptEditor is a stand-in $EDITOR that leaves the file it is given as it
// is, or "" on Windows, where it is a POSIX shell script.
func keptEditor(t *testing.T) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		return ""
	}
	p := filepath.Join(t.TempDir(), "editor.sh")
	require.NoError(t, os.WriteFile(p, []byte("#!/bin/sh\nexit 0\n"), 0o700))
	return p
}

// TestConfigEdit_OpensABrokenFile pins the #2616 review's --edit finding:
// `config --edit --file F` loaded F before it opened the editor, so a file
// that didn't load, the file a user runs --edit to fix, failed with "failed
// to load config", exit 1, and the editor never opened.
func TestConfigEdit_OpensABrokenFile(t *testing.T) {
	for name, broken := range map[string]string{
		"YAML syntax error":   brokenConfig,
		"magika.timeout 0s":   "magika:\n  timeout: 0s\n",
		"logging.level loud":  "logging:\n  level: loud\n",
		"max_concurrency 500": "upload:\n  max_concurrency: 500\n",
	} {
		t.Run(name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("USERPROFILE", home)
			path := filepath.Join(t.TempDir(), "cargoship.yaml")
			require.NoError(t, os.WriteFile(path, []byte(floored(broken)), 0o600))
			t.Setenv("EDITOR", writeEditor(t, "aws:\n  region: eu-west-1\n"))
			t.Setenv("VISUAL", "")

			out, err := runRootAll(t, "config", "--edit", "--file", path)
			require.NoError(t, err, "the editor opens on the file, and its fix is taken:\n%s", out)
			got, err := os.ReadFile(path)
			require.NoError(t, err)
			assert.Equal(t, floored("aws:\n  region: eu-west-1\n"), string(got), "the editor ran")
		})
	}
}
