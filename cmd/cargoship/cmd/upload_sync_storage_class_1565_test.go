package cmd

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestUploadSync_BadDefaultStorageClassNamesTheKey pins #1565: upload and sync
// reported a storage.default_storage_class S3 doesn't have as
// `invalid --storage-class "X"`, naming a flag the user didn't pass. They name
// the key and the file, as the other writers do (#1532). A bad --storage-class
// is still reported as the flag.
func TestUploadSync_BadDefaultStorageClassNamesTheKey(t *testing.T) {
	src := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(src, "a.txt"), []byte("cargoship-test 1565 bad class\n"), 0o600))
	const badFile = "storage:\n  default_storage_class: GLACIER_FAST\n"
	common := []string{"--region", "us-east-1", "--quiet", "--ignore-budget"}
	for _, tc := range []struct {
		name, config, want, notWant string
		args                        []string
	}{
		{"upload, from the file", badFile, "storage.default_storage_class", "invalid --storage-class",
			append([]string{"upload", src, "s3://bkt/p"}, common...)},
		{"sync, from the file", badFile, "storage.default_storage_class", "invalid --storage-class",
			append([]string{"sync", src, "s3://bkt/p"}, common...)},
		{"upload --storage-class", "", "invalid --storage-class", "storage.default_storage_class",
			append([]string{"upload", src, "s3://bkt/p", "--storage-class", "GLACIER_FAST"}, common...)},
		{"sync --storage-class", "", "invalid --storage-class", "storage.default_storage_class",
			append([]string{"sync", src, "s3://bkt/p", "--storage-class", "GLACIER_FAST"}, common...)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := configHome(t, tc.config)
			_, err := runWithConfig(t, tc.args...)
			require.Error(t, err, "%s must refuse the class GLACIER_FAST", tc.name)
			assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
			assert.Contains(t, err.Error(), tc.want)
			assert.NotContains(t, err.Error(), tc.notWant)
			assert.Contains(t, err.Error(), "GLACIER_FAST")
			if tc.config != "" {
				assert.Contains(t, err.Error(), ".cargoship.yaml", "the error names the file")
			}
			assert.Empty(t, fake.seen(), "nothing may be sent to S3 before the refusal")
		})
	}
}
