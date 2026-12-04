package cmd

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestConfigBooleanNotABool_RefusesTheRun pins #1460: a quoted
// security.require_encryption: "true" used to decode as unset, so upload ran
// with no KMS key and exited 0. A boolean key that isn't true or false now
// stops every command that reads the config, exit 2, naming the key and the
// value.
func TestConfigBooleanNotABool_RefusesTheRun(t *testing.T) {
	src := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(src, "a.txt"), []byte("cargoship-test\n"), 0o600))

	for _, tc := range []struct {
		name, text, key, value string
		args                   []string
	}{
		{"upload, quoted require_encryption", "security:\n  require_encryption: \"true\"\n",
			"security.require_encryption", `"true"`, []string{"upload", src, "s3://b/p", "--quiet"}},
		{"sync, numeric require_encryption", "security:\n  require_encryption: 1\n",
			"security.require_encryption", `"1"`, []string{"sync", src, "s3://b/p", "--quiet"}},
		{"upload, quoted sse_encryption", "storage:\n  sse_encryption: \"false\"\n",
			"storage.sse_encryption", `"false"`, []string{"upload", src, "s3://b/p", "--quiet"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := unparseableConfigHome(t, tc.text)
			out, err := runRoot(t, tc.args...)
			require.Error(t, err, "a non-boolean %s must refuse the run: %s", tc.key, out)
			assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
			assert.Contains(t, err.Error(), path)
			assert.Contains(t, err.Error(), tc.key+" must be true or false")
			assert.Contains(t, err.Error(), tc.value)
		})
	}
}

// TestConfigValidate_ReportsNonBool: config --validate used to report a
// quoted require_encryption as valid, with 0 warnings (#1460). It must fail
// and name the key.
func TestConfigValidate_ReportsNonBool(t *testing.T) {
	unparseableConfigHome(t, "security:\n  require_encryption: \"true\"\n")
	var err error
	var buf bytes.Buffer
	out := captureStdout(t, func() {
		root := NewRootCmd(&buf)
		root.SetArgs([]string{"config", "--validate"})
		root.SetOut(&buf)
		root.SetErr(&buf)
		err = root.Execute()
	})
	require.Error(t, err, "a config whose require_encryption isn't a boolean doesn't validate: %s", out)
	assert.Contains(t, out, "security.require_encryption must be true or false")
	assert.NotContains(t, out, "Configuration is valid")
}
