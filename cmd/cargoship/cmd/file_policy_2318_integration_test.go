//go:build integration

package cmd

import (
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestSecurityPolicyKeys_WritersRefuseAndReadersRun pins #2318 on the
// emulator. With security.blocked_extensions in the config file, which
// nothing enforces, upload stored the .exe it named and exited 0. It now
// refuses, exit 2, and stores nothing, with --ignore-budget too; list, verify
// and restore of an upload stored before still run, since the key concerns
// writes.
func TestSecurityPolicyKeys_WritersRefuseAndReadersRun(t *testing.T) {
	path := unparseableConfigHome(t, "")
	e := newUploadEmulator(t)
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test policy 2318\n", "b/c.exe": "cargoship-test 2318\n"})
	stored := fmt.Sprintf("policy-2318-%d", time.Now().UnixNano())
	id := e.uploadedIDWith(t, src, stored)
	require.NoError(t, os.WriteFile(path, []byte("security:\n  blocked_extensions: [.exe]\n"), 0o600))

	for _, ignore := range []bool{false, true} {
		prefix := fmt.Sprintf("policy-2318-w-%d", time.Now().UnixNano())
		args := []string{"upload", src, "s3://" + e.bucket + "/" + prefix, "--region", testRegion, "--quiet"}
		if ignore {
			args = append(args, "--ignore-budget")
		}
		out, err := runRootAll(t, args...)
		require.Error(t, err, "upload must refuse a policy it doesn't enforce (%v): %s", args, out)
		assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
		assert.Contains(t, err.Error(), "security.blocked_extensions")
		assert.Contains(t, err.Error(), "CargoShip doesn't enforce it")
		assert.Empty(t, e.keys(t, prefix), "nothing may be stored")
	}

	url := "s3://" + e.bucket + "/" + stored + "/uploads/" + id
	for _, args := range [][]string{
		{"list", url, "--region", testRegion},
		{"verify", url, "--region", testRegion},
		{"restore", url, t.TempDir(), "--all", "--region", testRegion},
	} {
		out, err := runRootAll(t, args...)
		require.NoError(t, err, "%v writes nothing, so it isn't refused: %s", args, out)
	}
}
