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

// encryptionConfigHome points HOME at a config file with text, and the budget
// store at a temp file.
func encryptionConfigHome(t *testing.T, text string) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	useBudgetStore(t)
	t.Chdir(t.TempDir())
	require.NoError(t, os.WriteFile(filepath.Join(home, ".cargoship.yaml"), []byte(floored(text)), 0o600))
}

// TestWriters_ApplyTheKMSKey pins #1459 against the emulator: create upload and
// migrate ignored storage.kms_key_id and security.require_encryption, so they
// wrote every object under the bucket's default encryption and exited 0. The
// config file's key, or --kms-key-id, must now reach every object they store,
// chunked and direct alike.
func TestWriters_ApplyTheKMSKey(t *testing.T) {
	e := newUploadEmulator(t)
	fileKey, flagKey := e.newKey(t), e.newKey(t)
	withFileKey := fmt.Sprintf("security:\n  require_encryption: true\nstorage:\n  kms_key_id: %s\n", fileKey)

	for _, tc := range []struct {
		name, config, want string
		run                func(t *testing.T, prefix string) (string, error)
	}{
		{"create upload, chunked, file key", withFileKey, fileKey, func(t *testing.T, prefix string) (string, error) {
			src := t.TempDir()
			plantChunkedSource(t, src, "kms-1459")
			return e.createUpload(t, src, "--prefix", prefix)
		}},
		{"create upload, direct, file key", withFileKey, fileKey, func(t *testing.T, prefix string) (string, error) {
			src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 1459 a\n", "d/b.txt": "cargoship-test 1459 b\n"})
			return e.createUpload(t, src, "--prefix", prefix)
		}},
		{"create upload, --kms-key-id beats the file", withFileKey, flagKey, func(t *testing.T, prefix string) (string, error) {
			src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 1459 flag\n"})
			return e.createUpload(t, src, "--prefix", prefix, "--kms-key-id", flagKey)
		}},
		{"migrate, file key", withFileKey, fileKey, func(t *testing.T, prefix string) (string, error) {
			key := fmt.Sprintf("legacy/kms-%d.tar.gz", time.Now().UnixNano())
			putLegacyArchive(t, e, key, migrateSource("kms-1459"))
			return e.runMigrate(t, key, prefix)
		}},
		{"migrate, --kms-key-id", "security:\n  require_encryption: true\n", flagKey, func(t *testing.T, prefix string) (string, error) {
			key := fmt.Sprintf("legacy/kms-flag-%d.tar.gz", time.Now().UnixNano())
			putLegacyArchive(t, e, key, migrateSource("kms-1459-flag"))
			return e.runMigrate(t, key, prefix, "--kms-key-id", flagKey)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			encryptionConfigHome(t, tc.config)
			prefix := fmt.Sprintf("kms-1459-%s-%d", strings.ReplaceAll(strings.ReplaceAll(tc.name, " ", ""), ",", "-"), time.Now().UnixNano())
			out, err := tc.run(t, prefix)
			require.NoError(t, err, out)
			assertAllSSEKMS(t, e, prefix, tc.want)
		})
	}
}

// TestWriters_RequireEncryptionWritesNothing: with security.require_encryption
// and no key, create upload and migrate are refused before anything is stored
// (#1459).
func TestWriters_RequireEncryptionWritesNothing(t *testing.T) {
	e := newUploadEmulator(t)
	for _, tc := range []struct {
		name string
		run  func(t *testing.T, prefix string) (string, error)
	}{
		{"create upload", func(t *testing.T, prefix string) (string, error) {
			return e.createUpload(t, writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 1459 none\n"}), "--prefix", prefix)
		}},
		{"migrate", func(t *testing.T, prefix string) (string, error) {
			key := fmt.Sprintf("legacy/none-%d.tar.gz", time.Now().UnixNano())
			putLegacyArchive(t, e, key, migrateSource("none-1459"))
			return e.runMigrate(t, key, prefix)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			encryptionConfigHome(t, "security:\n  require_encryption: true\n")
			prefix := fmt.Sprintf("none-1459-%d", time.Now().UnixNano())
			out, err := tc.run(t, prefix)
			require.Error(t, err, "%s must refuse to run without a KMS key: %s", tc.name, out)
			assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
			assert.Contains(t, err.Error(), "security.require_encryption")
			assert.Empty(t, e.keys(t, prefix), "nothing may be stored")
		})
	}
}
