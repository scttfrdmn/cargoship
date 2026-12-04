//go:build integration

package cmd

import (
	"context"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// readRefreshedTree writes one file for each class --auto-tier's default
// thresholds reach, each with its own extension, so the shard estimate, which
// samples one file per extension, reads every one. Each file's access time is
// a little older than its modification time: a file not read since it was last
// written. That is the case a read refreshes the access time in on macOS
// (APFS) and on Linux under relatime, the default mount options, so a read by
// CargoShip before the scan shows. It returns the tree and the class each
// file's age maps to.
func readRefreshedTree(t *testing.T) (string, map[string]cargoconfig.StorageClass) {
	t.Helper()
	src := t.TempDir()
	files := []struct {
		name  string
		age   time.Duration
		class cargoconfig.StorageClass
	}{
		{"archive.bin", 400 * 24 * time.Hour, cargoconfig.StorageClassDeepArchive},
		{"cold.csv", 120 * 24 * time.Hour, cargoconfig.StorageClassGlacier},
		{"warm.log", 45 * 24 * time.Hour, cargoconfig.StorageClassStandardIA},
		{"hot.txt", time.Hour, cargoconfig.StorageClassStandard},
	}
	want := map[string]cargoconfig.StorageClass{}
	for i, f := range files {
		body := fmt.Sprintf("cargoship-test auto-tier atime %s %0*d\n", f.name, 200*(i+1), 0)
		p := filepath.Join(src, f.name)
		require.NoError(t, os.WriteFile(p, []byte(body), 0o600))
		at := time.Now().Add(-f.age)
		require.NoError(t, os.Chtimes(p, at, at.Add(time.Minute)))
		want[f.name] = f.class
	}
	return src, want
}

// classOfEachFile reads, from the final manifest under prefix and S3, the class
// of the object each file was stored in, by file name.
func (e *uploadEmulator) classOfEachFile(t *testing.T, prefix string) map[string]cargoconfig.StorageClass {
	t.Helper()
	ms := e.manifestsUnder(t, prefix)
	require.Len(t, ms, 1, "one upload under %s", prefix)
	got := map[string]cargoconfig.StorageClass{}
	for _, f := range ms[0].Files {
		key := f.S3Key
		if !strings.HasPrefix(key, prefix+"/") { // a chunk's key is relative to the prefix
			key = prefix + "/" + key
		}
		h, err := e.s3.HeadObject(context.Background(), &s3.HeadObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(key)})
		require.NoError(t, err, key)
		class := cargoconfig.StorageClass(h.StorageClass)
		if class == "" {
			class = cargoconfig.StorageClassStandard // S3 omits the header for STANDARD
		}
		got[path.Base(f.Path)] = class
	}
	return got
}

// TestUpload_AutoTierShardEstimateKeepsAccessTimes pins #1539. With
// --auto-tier and the automatic shard count, the shard estimate reads a sample
// of each extension before the scan. Where that read refreshed the access time
// (Linux relatime, macOS), the scan then saw the file as just accessed and
// stored it in STANDARD whatever its age. The tier now comes from each file's
// access time as it was before CargoShip read it.
func TestUpload_AutoTierShardEstimateKeepsAccessTimes(t *testing.T) {
	e := newUploadEmulator(t)
	for _, tc := range []struct {
		name string
		args []string
	}{
		// One object per file, each in its file's class (#1014). Direct mode
		// refuses --shard-count, so its shard count is always estimated.
		{"direct", []string{"--force-direct-upload"}},
		// A chunk for each tier.
		{"chunked", []string{"--direct-upload=false", "--tier-strategy", "tier-aware"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src, want := readRefreshedTree(t)
			prefix := "autotier-atime-estimate-" + tc.name
			_, err := e.upload(t, src, prefix, append([]string{"--auto-tier", "--yes"}, tc.args...)...)
			require.NoError(t, err)
			assert.Equal(t, want, e.classOfEachFile(t, prefix),
				"each file in the class its age maps to, not STANDARD because the shard estimate read it")
		})
	}
}

// TestUpload_AutoTierLaterUploadKeepsAccessTimes pins #1516's first half: an
// upload read every file, and where that refreshed the access times, a later
// --auto-tier upload of the same tree stored every file in STANDARD. On Linux
// CargoShip now reads with O_NOATIME, which leaves the access time alone for a
// file the process owns (or with CAP_FOWNER). macOS and Windows have no such
// open flag, so there a later upload still sees CargoShip's own reads.
func TestUpload_AutoTierLaterUploadKeepsAccessTimes(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skipf("only Linux lets a reader leave the access time alone (O_NOATIME); %s has no such flag", runtime.GOOS)
	}
	e := newUploadEmulator(t)
	src, want := readRefreshedTree(t)
	// The first upload reads every file in full, as an upload of the tree
	// before this one would.
	_, err := e.upload(t, src, "autotier-atime-first", "--force-direct-upload")
	require.NoError(t, err)
	// --shard-count: no shard estimate, so only the first upload's reads are
	// in play (the estimate's are #1539's).
	prefix := "autotier-atime-later"
	_, err = e.upload(t, src, prefix, "--auto-tier", "--yes", "--direct-upload=false",
		"--tier-strategy", "tier-aware", "--shard-count", "4")
	require.NoError(t, err)
	assert.Equal(t, want, e.classOfEachFile(t, prefix),
		"each file in the class its age maps to, not STANDARD because the first upload read it")
}
