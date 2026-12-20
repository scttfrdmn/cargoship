package cmd

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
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
	{"YAML syntax error", brokenConfig, true},
	{"quoted require_encryption", "security:\n  require_encryption: \"true\"\n", true},
	// #2616 item 2: YAML 1.1 booleans, which the commands read and enforce,
	// failed config --validate's own decode, exit 1.
	{"require_encryption: yes", "security:\n  require_encryption: yes\n", false},
	{"sse_encryption: off", "storage:\n  sse_encryption: off\n", false},
	{"require_encryption: on, sse_encryption: no", "security:\n  require_encryption: on\nstorage:\n  sse_encryption: no\n", true},
	// #2616 item 3: a batch_size the detector defaults.
	{"magika enabled, batch_size 0", "magika:\n  enabled: true\n  batch_size: 0\n", false},
	{"magika enabled, batch_size 50000", "magika:\n  enabled: true\n  batch_size: 50000\n", false},
	// Keys no command reads are warned about, whatever their value.
	{"upload.max_concurrency 0", "upload:\n  max_concurrency: 0\n", false},
	{"upload.max_concurrency not a number", "upload:\n  max_concurrency: lots\n", false},
	{"upload.chunk_size not a size", "upload:\n  chunk_size: big\n", false},
	{"logging.level unknown", "logging:\n  level: loud\n", false},
	{"metrics enabled with no namespace", "metrics:\n  enabled: true\n  namespace: \"\"\n", false},
	{"metrics.enabled: yes", "metrics:\n  enabled: yes\n", false},
	{"cargohold out of range", "cargohold:\n  shard_count: 0\n  compression_level: 99\n  shard_strategy: nope\n", false},
	{"upload not a mapping", "upload: 5\n", false},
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
// values the commands take (a magika.batch_size of 0, keys nothing reads),
// and never checked a relative upload_history_location, which cost history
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
		})
	}
}
