//go:build integration

package cmd

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestBudgetGate_RefusesASourceItCannotSize pins #1682: upload and create
// upload sized the source for the budget gate with a scan whose error they
// dropped, so a source the scan couldn't read was priced at 0 bytes and passed
// every cap. The pipeline's own scan failed on the same paths, so nothing was
// uploaded, but only by that coincidence. The gate now refuses the upload
// itself.
func TestBudgetGate_RefusesASourceItCannotSize(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs a directory the test user can't read")
	}
	e := newUploadEmulator(t)
	useBudgetStore(t)
	runBudgetCmd(t, "set", "--global", "--volume", tinyGB)
	src := budgetSource(t)
	locked := filepath.Join(src, "locked")
	require.NoError(t, os.Mkdir(locked, 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(locked, "c.bin"), []byte("cargoship-test locked"), 0o600))
	require.NoError(t, os.Chmod(locked, 0o000))
	t.Cleanup(func() { _ = os.Chmod(locked, 0o750) })

	for _, tc := range []struct {
		name string
		run  func(prefix string) (string, error)
	}{
		{"upload", func(prefix string) (string, error) {
			// Not e.upload, which passes --ignore-budget.
			var out bytes.Buffer
			c := NewUploadCmd()
			c.SetArgs([]string{src, "s3://" + e.bucket + "/" + prefix, "--region", testRegion, "--quiet"})
			c.SetOut(&out)
			c.SetErr(&out)
			c.SilenceUsage = true
			err := c.Execute()
			return out.String(), err
		}},
		{"create upload", func(prefix string) (string, error) {
			return e.createUpload(t, src, "--prefix", prefix)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prefix := fmt.Sprintf("scan-%d", time.Now().UnixNano())
			out, err := tc.run(prefix)
			require.Error(t, err, out)
			assert.Contains(t, err.Error(), "the budget check can't size", "the gate must refuse a source it can't size")
			assert.Contains(t, err.Error(), locked, "and say what it couldn't read")
			assert.Empty(t, e.keys(t, prefix), "nothing may be written")
		})
	}
}
