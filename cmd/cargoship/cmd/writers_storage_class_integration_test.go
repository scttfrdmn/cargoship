//go:build integration

package cmd

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// TestWriters_StoreInTheDefaultStorageClass pins #1532 against the emulator:
// create upload and migrate stored every data object in STANDARD whatever the
// config file's storage.default_storage_class said. The file's class is now
// their default; --storage-class still wins.
func TestWriters_StoreInTheDefaultStorageClass(t *testing.T) {
	e := newUploadEmulator(t)
	for _, tc := range []struct {
		name string
		want cargoconfig.StorageClass
		run  func(t *testing.T, prefix string) (string, error)
	}{
		{"create upload, chunked, from the file", cargoconfig.StorageClassStandardIA, func(t *testing.T, prefix string) (string, error) {
			src := t.TempDir()
			plantChunkedSource(t, src, "class-1532")
			return e.createUpload(t, src, "--prefix", prefix, "--ignore-budget")
		}},
		{"create upload, --storage-class beats the file", cargoconfig.StorageClassGlacierIR, func(t *testing.T, prefix string) (string, error) {
			src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 1532 flag\n"})
			return e.createUpload(t, src, "--prefix", prefix, "--ignore-budget", "--storage-class", "GLACIER_IR")
		}},
		{"migrate, from the file", cargoconfig.StorageClassStandardIA, func(t *testing.T, prefix string) (string, error) {
			key := fmt.Sprintf("legacy/class-%d.tar.gz", time.Now().UnixNano())
			putLegacyArchive(t, e, key, migrateSource("class-1532"))
			return e.runMigrate(t, key, prefix, "--ignore-budget")
		}},
		{"migrate, --storage-class beats the file", cargoconfig.StorageClassGlacierIR, func(t *testing.T, prefix string) (string, error) {
			key := fmt.Sprintf("legacy/class-flag-%d.tar.gz", time.Now().UnixNano())
			putLegacyArchive(t, e, key, migrateSource("class-1532-flag"))
			return e.runMigrate(t, key, prefix, "--ignore-budget", "--storage-class", "GLACIER_IR")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			encryptionConfigHome(t, "storage:\n  default_storage_class: STANDARD_IA\n")
			prefix := fmt.Sprintf("class-1532-%d", time.Now().UnixNano())
			out, err := tc.run(t, prefix)
			require.NoError(t, err, out)
			stored := e.storedByClass(t, prefix)
			require.NotEmpty(t, stored, "no data objects under %s", prefix)
			for class, s := range stored {
				assert.Equal(t, tc.want, class, "%d object(s) stored in %s", s.objects, class)
			}
		})
	}
}
