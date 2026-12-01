//go:build integration

package cmd

import (
	"bytes"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/fleet"
)

// TestFleetLockStatus_UnversionedBucketExits1 pins #1308 against the
// emulator: a fresh bucket has neither versioning nor Object Lock, and
// lock-status reported CRITICAL but exited 0. GetBucketVersioning needs the
// emulator, so newUploadEmulator skips without it.
func TestFleetLockStatus_UnversionedBucketExits1(t *testing.T) {
	e := newUploadEmulator(t)
	var out, errOut bytes.Buffer
	c := NewFleetCmd()
	c.SetArgs([]string{"lock-status", "s3://" + e.bucket + "/nas", "--json", "--region", testRegion})
	c.SetOut(&out)
	c.SetErr(&errOut)
	c.SilenceUsage = true
	err := c.Execute()

	var r fleet.ImmutabilityReport
	require.NoError(t, json.Unmarshal(out.Bytes(), &r), "stdout must still be the report:\n%s", out.String())
	assert.Equal(t, fleet.SevCritical, r.Worst(), "a bucket without versioning must be CRITICAL:\n%s", out.String())
	require.Error(t, err, "lock-status exited 0 on a CRITICAL report:\n%s", out.String())
	assert.Equal(t, ExitError, ExitCode(err))
	assert.Contains(t, err.Error(), "versioning")
}
