package cmd

import (
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fileClassConfig sets storage.default_storage_class.
const fileClassConfig = "storage:\n  default_storage_class: STANDARD_IA\n"

// putClasses is the set of storage classes the fake S3 saw on the requests
// that store an object (PutObject, CreateMultipartUpload), sorted. A request
// without the header (S3's STANDARD) isn't counted.
func putClasses(reqs []recordedReq) []string {
	seen := map[string]bool{}
	for _, r := range reqs {
		if (r.method == http.MethodPut || r.method == http.MethodPost) && r.storageClass != "" {
			seen[r.storageClass] = true
		}
	}
	out := make([]string, 0, len(seen))
	for c := range seen {
		out = append(out, c)
	}
	sort.Strings(out)
	return out
}

// TestWriters_DefaultStorageClassIsRead pins #1532: the config file's
// storage.default_storage_class was applied only by upload and sync. create
// upload and ghostship run stored their data in STANDARD (the flag's default)
// whatever the file said. The file's class is now their default, and a flag,
// or a ghostship config's class, still wins.
func TestWriters_DefaultStorageClassIsRead(t *testing.T) {
	src := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(src, "a.txt"), []byte("cargoship-test 1532 storage class\n"), 0o600))
	box := func(t *testing.T, classLine string) string {
		t.Helper()
		p := filepath.Join(t.TempDir(), "box.yaml")
		body := "id: box-1\nversion: 1\ns3_config:\n  bucket: bkt\n" + classLine + "watch_paths:\n  - path: " + src + "\n"
		require.NoError(t, os.WriteFile(p, []byte(floored(body)), 0o600))
		return p
	}
	ghostship := []string{"--once", "--ignore-budget", "--region", "us-east-1"}

	for _, tc := range []struct {
		name string
		args func(t *testing.T) []string
		want string
	}{
		{"create upload, from the file", func(t *testing.T) []string {
			return []string{"create", "upload", src, "--bucket", "bkt", "--region", "us-east-1", "--quiet", "--ignore-budget"}
		}, "STANDARD_IA"},
		{"create upload, --storage-class beats the file", func(t *testing.T) []string {
			return []string{"create", "upload", src, "--bucket", "bkt", "--region", "us-east-1", "--quiet", "--ignore-budget",
				"--storage-class", "GLACIER_IR"}
		}, "GLACIER_IR"},
		{"ghostship run SOURCE_DIR S3_URL, from the file", func(t *testing.T) []string {
			return append([]string{"ghostship", "run", src, "s3://bkt/nas", "--writer-id", "box-1"}, ghostship...)
		}, "STANDARD_IA"},
		{"ghostship run SOURCE_DIR S3_URL, --storage-class beats the file", func(t *testing.T) []string {
			return append([]string{"ghostship", "run", src, "s3://bkt/nas", "--writer-id", "box-1", "--storage-class", "GLACIER_IR"}, ghostship...)
		}, "GLACIER_IR"},
		{"ghostship run --config naming no class, from the file", func(t *testing.T) []string {
			return append([]string{"ghostship", "run", "--config", box(t, "")}, ghostship...)
		}, "STANDARD_IA"},
		{"ghostship run --config, s3_config.storage_class beats the file", func(t *testing.T) []string {
			return append([]string{"ghostship", "run", "--config", box(t, "  storage_class: GLACIER_IR\n")}, ghostship...)
		}, "GLACIER_IR"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := configHome(t, fileClassConfig)
			out, _ := runWithConfig(t, tc.args(t)...) // the fake refuses the PutObject
			require.NotNil(t, firstPut(fake.seen()), "no PutObject sent: %s", out)
			assert.Equal(t, []string{tc.want}, putClasses(fake.seen()), "the classes the data was stored in")
		})
	}
}

// TestWriters_BadDefaultStorageClassIsUsage: a storage.default_storage_class
// S3 doesn't have is refused, exit 2, naming the key and the file, before any
// S3 request (#1532), by each writer that now reads it. ghostship run also
// refuses a --storage-class S3 doesn't have, which it used to send to S3.
func TestWriters_BadDefaultStorageClassIsUsage(t *testing.T) {
	src := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(src, "a.txt"), []byte("cargoship-test 1532 bad class\n"), 0o600))
	for _, tc := range []struct {
		name, config, want string
		args               []string
	}{
		{"create upload", "storage:\n  default_storage_class: GLACIER_FAST\n", "storage.default_storage_class",
			[]string{"create", "upload", src, "--bucket", "bkt", "--region", "us-east-1", "--quiet", "--ignore-budget"}},
		{"migrate", "storage:\n  default_storage_class: GLACIER_FAST\n", "storage.default_storage_class",
			[]string{"migrate", "s3://bkt/legacy/a.tar.gz", "s3://bkt/mig", "--region", "us-east-1", "--quiet", "--ignore-budget"}},
		{"ghostship run", "storage:\n  default_storage_class: GLACIER_FAST\n", "storage.default_storage_class",
			[]string{"ghostship", "run", src, "s3://bkt/nas", "--writer-id", "box-1", "--once", "--ignore-budget", "--region", "us-east-1"}},
		{"ghostship run --storage-class", "", "--storage-class",
			[]string{"ghostship", "run", src, "s3://bkt/nas", "--writer-id", "box-1", "--once", "--ignore-budget", "--region", "us-east-1",
				"--storage-class", "GLACIER_FAST"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := configHome(t, tc.config)
			_, err := runWithConfig(t, tc.args...)
			require.Error(t, err, "%s must refuse the class GLACIER_FAST", tc.name)
			assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
			assert.Contains(t, err.Error(), tc.want)
			assert.Contains(t, err.Error(), "GLACIER_FAST")
			if tc.config != "" {
				assert.Contains(t, err.Error(), ".cargoship.yaml")
			}
			assert.Empty(t, fake.seen(), "nothing may be sent to S3 before the refusal")
		})
	}
}
