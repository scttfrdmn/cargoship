//go:build integration

package cmd

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestUnparseableConfig_UploadWithoutAKMSKeyIsRefused pins #1349 end to end,
// against the emulator: the config sets security.require_encryption and has a
// syntax error further down. The upload used to warn, drop the whole file and
// store the data without a KMS key. It must be refused, with nothing written.
func TestUnparseableConfig_UploadWithoutAKMSKeyIsRefused(t *testing.T) {
	e := newUploadEmulator(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("CARGOSHIP_BUDGET_STORE", filepath.Join(home, "budgets.json"))
	t.Chdir(t.TempDir())
	path := filepath.Join(home, ".cargoship.yaml")
	require.NoError(t, os.WriteFile(path, []byte(floored(brokenConfig)), 0o600))
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test unparseable config\n"})
	prefix := fmt.Sprintf("broken-config-%d", time.Now().UnixNano())

	_, err := runRoot(t, "upload", src, "s3://"+e.bucket+"/"+prefix, "--region", testRegion, "--quiet")
	require.Error(t, err, "an upload under a config file that can't be parsed must be refused")
	assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
	assert.Contains(t, err.Error(), path)
	assert.Empty(t, e.keys(t, prefix), "nothing may be stored when the config's encryption rule can't be read")
}
