//go:build integration

package cmd

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// oldSetupClasses is the security.allowed_storage_classes list cargoship
// setup wrote before v0.42.0, in the order it wrote it.
var oldSetupClasses = []string{"STANDARD", "STANDARD_IA", "ONEZONE_IA", "INTELLIGENT_TIERING", "GLACIER", "DEEP_ARCHIVE"}

// oldSetupFile is a config file's text as an older setup saved it, the
// whole Config, with classes for its security.allowed_storage_classes.
func oldSetupFile(classes ...string) string {
	return "aws:\n    region: us-east-1\nsecurity:\n    require_encryption: false\n    allowed_storage_classes:\n        - " +
		strings.Join(classes, "\n        - ") + "\n"
}

// TestSecurityPolicyKeys_EveryCommandRefuses pins #2318 on the emulator, as
// #3171 left it. With security.blocked_extensions in the config file, which
// nothing enforces, upload stored the .exe it named and exited 0. #2318
// made the writers refuse, exit 2, and store nothing, with --ignore-budget
// too, while list, verify and restore ran. Since #3171 the key is refused as
// every key nothing reads is: by every command, the readers too, exit 2, and
// restore writes nothing.
func TestSecurityPolicyKeys_EveryCommandRefuses(t *testing.T) {
	path := unparseableConfigHome(t, "")
	e := newUploadEmulator(t)
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test policy 2318\n", "b/c.exe": "cargoship-test 2318\n"})
	stored := fmt.Sprintf("policy-2318-%d", time.Now().UnixNano())
	id := e.uploadedIDWith(t, src, stored)
	require.NoError(t, os.WriteFile(path, []byte(floored("security:\n  blocked_extensions: [.exe]\n")), 0o600))

	refused := func(t *testing.T, args []string) {
		t.Helper()
		out, err := runRootAll(t, args...)
		require.Error(t, err, "%v must refuse a key nothing reads: %s", args, out)
		assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
		assert.Contains(t, err.Error(), path)
		assert.Contains(t, err.Error(), "security.blocked_extensions (line 2) is not a key CargoShip reads")
	}
	for _, ignore := range []bool{false, true} {
		prefix := fmt.Sprintf("policy-2318-w-%d", time.Now().UnixNano())
		args := []string{"upload", src, "s3://" + e.bucket + "/" + prefix, "--region", testRegion, "--quiet"}
		if ignore {
			args = append(args, "--ignore-budget")
		}
		refused(t, args)
		assert.Empty(t, e.keys(t, prefix), "nothing may be stored")
	}

	url := "s3://" + e.bucket + "/" + stored + "/uploads/" + id
	dest := filepath.Join(t.TempDir(), "restored")
	for _, args := range [][]string{
		{"list", url, "--region", testRegion},
		{"verify", url, "--region", testRegion},
		{"restore", url, dest, "--all", "--region", testRegion},
	} {
		refused(t, args)
	}
	assert.NoDirExists(t, dest, "a refused restore wrote")
}

// TestOldSetupDefaultStorageClasses_UploadIsRefused pins the #2318 review
// on the emulator, as #3171 left it: with a config file as an older setup
// saved it, whose security.allowed_storage_classes is the six-class default
// (here in an order of its own), upload stored its upload and exited 0, and
// with one class less it was refused. Since #3171 the list is refused in
// any order, exit 2, as every key nothing reads is, and nothing is stored.
func TestOldSetupDefaultStorageClasses_UploadIsRefused(t *testing.T) {
	path := unparseableConfigHome(t, "")
	e := newUploadEmulator(t)
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test old setup 2318\n"})

	for _, classes := range [][]string{
		{"INTELLIGENT_TIERING", "STANDARD", "DEEP_ARCHIVE", "STANDARD_IA", "GLACIER", "ONEZONE_IA"},
		oldSetupClasses,
		oldSetupClasses[:5],
	} {
		require.NoError(t, os.WriteFile(path, []byte(floored(oldSetupFile(classes...))), 0o600))
		prefix := fmt.Sprintf("old-setup-2318-%d", time.Now().UnixNano())
		out, err := runRootAll(t, "upload", src, "s3://"+e.bucket+"/"+prefix, "--region", testRegion, "--quiet")
		require.Error(t, err, "the list an older setup wrote is refused (%v): %s", classes, out)
		assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
		assert.Contains(t, err.Error(), "security.allowed_storage_classes (line 5) is not a key CargoShip reads")
		assert.Empty(t, e.keys(t, prefix), "nothing may be stored")
	}
}
