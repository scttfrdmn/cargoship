//go:build integration

package cmd

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
)

// globalRecordedVolumeGB is the volume the budget store has recorded in all.
func globalRecordedVolumeGB(t *testing.T) float64 {
	t.Helper()
	mgr, err := loadCostManager(context.Background())
	require.NoError(t, err)
	return mgr.GetGlobalTeamBudgetStatus().CurrentVolumeGB
}

// TestCreateUpload_EnforcesTheGlobalVolumeCap is #1249: `create upload` writes
// the same archive as upload but made no budget call, so it ran past the
// global ceiling.
func TestCreateUpload_EnforcesTheGlobalVolumeCap(t *testing.T) {
	e := newUploadEmulator(t)
	useBudgetStore(t)
	runBudgetCmd(t, "set", "--global", "--volume", tinyGB)
	src := budgetSource(t)
	prefix := fmt.Sprintf("create-cap-%d", time.Now().UnixNano())

	out, err := e.createUpload(t, src, "--prefix", prefix)
	require.Error(t, err, "create upload must refuse an upload over the global volume cap: %s", out)
	var quota *cost.VolumeQuotaExceededError
	assert.True(t, errors.As(err, &quota), "want a VolumeQuotaExceededError, got %v", err)
	assert.Empty(t, e.keys(t, prefix), "nothing may be written over the cap")

	out, err = e.createUpload(t, src, "--prefix", prefix, "--ignore-budget")
	require.NoError(t, err, "--ignore-budget skips the check: %s", out)
	assert.NotEmpty(t, e.keys(t, prefix))
}

// TestCreateUpload_ProjectBudgetGatesAndRecords: --project attributes the
// upload to a project budget, records what it stored, and refuses the upload
// that would exceed the quota.
func TestCreateUpload_ProjectBudgetGatesAndRecords(t *testing.T) {
	e := newUploadEmulator(t)
	useBudgetStore(t)
	runBudgetCmd(t, "set", "createproj", "--volume", "1")
	src := budgetSource(t)

	out, err := e.createUpload(t, src, "--prefix", fmt.Sprintf("create-proj-a-%d", time.Now().UnixNano()), "--project", "createproj")
	require.NoError(t, err, out)
	assert.Positive(t, recordedVolumeGB(t, "createproj"), "a completed create upload must be recorded against its project")

	runBudgetCmd(t, "set", "createproj", "--volume", tinyGB)
	prefix := fmt.Sprintf("create-proj-b-%d", time.Now().UnixNano())
	_, err = e.createUpload(t, src, "--prefix", prefix, "--project", "createproj")
	var quota *cost.VolumeQuotaExceededError
	require.True(t, errors.As(err, &quota), "want a VolumeQuotaExceededError, got %v", err)
	assert.Equal(t, "createproj", quota.ProjectID)
	assert.Empty(t, e.keys(t, prefix))
}

// TestCreateUpload_RecordsIntoAnExistingStore: without --project, an upload
// still counts toward the global ceiling once a budget store exists, across
// every SOURCE_DIR; an unbudgeted run never creates a store.
func TestCreateUpload_RecordsIntoAnExistingStore(t *testing.T) {
	e := newUploadEmulator(t)
	useBudgetStore(t)
	store := os.Getenv("CARGOSHIP_BUDGET_STORE")

	out, err := e.createUpload(t, budgetSource(t), "--prefix", fmt.Sprintf("create-nostore-%d", time.Now().UnixNano()))
	require.NoError(t, err, out)
	_, statErr := os.Stat(store)
	assert.True(t, errors.Is(statErr, os.ErrNotExist), "an unbudgeted create upload must not create a budget store")

	runBudgetCmd(t, "set", "--global", "--volume", "1")
	out, err = e.createUpload(t, budgetSource(t), budgetSource(t), "--prefix", fmt.Sprintf("create-store-%d", time.Now().UnixNano()))
	require.NoError(t, err, out)
	// Two sources of 2 x 64 KiB each.
	assert.InDelta(t, 4*float64(64<<10+15)/(1<<30), globalRecordedVolumeGB(t), 1e-9,
		"both uploads must count toward the global ceiling")
}

// putLegacyArchive stores files as a traditional tar.gz archive at key.
func putLegacyArchive(t *testing.T, e *uploadEmulator, key string, files map[string]string) {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(zw)
	for name, body := range files {
		require.NoError(t, tw.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(body))}))
		_, err := tw.Write([]byte(body))
		require.NoError(t, err)
	}
	require.NoError(t, tw.Close())
	require.NoError(t, zw.Close())
	_, err := e.s3.PutObject(context.Background(), &s3.PutObjectInput{
		Bucket: aws.String(e.bucket), Key: aws.String(key), Body: bytes.NewReader(buf.Bytes()),
	})
	require.NoError(t, err)
}

// runMigrate runs `cargoship migrate` in-process from a legacy archive at key
// to prefix in the emulator bucket.
func (e *uploadEmulator) runMigrate(t *testing.T, key, prefix string, args ...string) (string, error) {
	t.Helper()
	var out bytes.Buffer
	c := NewMigrateCmd()
	c.SetArgs(append([]string{"s3://" + e.bucket + "/" + key, "s3://" + e.bucket + "/" + prefix,
		"--region", testRegion, "--quiet", "--temp-dir", t.TempDir(), "--shard-count", "2"}, args...))
	c.SetOut(&out)
	c.SetErr(&out)
	c.SilenceUsage = true
	err := c.Execute()
	return out.String(), err
}

func migrateSource(tag string) map[string]string {
	return map[string]string{
		"data/a.bin": "cargoship-test " + tag + " " + strings.Repeat("a", 64<<10),
		"data/b.bin": "cargoship-test " + tag + " " + strings.Repeat("b", 64<<10),
	}
}

// TestMigrate_EnforcesTheGlobalVolumeCap is #1249: migrate re-uploads an
// archive in the format upload writes, but made no budget call.
func TestMigrate_EnforcesTheGlobalVolumeCap(t *testing.T) {
	e := newUploadEmulator(t)
	useBudgetStore(t)
	runBudgetCmd(t, "set", "--global", "--volume", tinyGB)
	key := fmt.Sprintf("legacy/cap-%d.tar.gz", time.Now().UnixNano())
	putLegacyArchive(t, e, key, migrateSource("cap"))
	prefix := fmt.Sprintf("migrate-cap-%d", time.Now().UnixNano())

	out, err := e.runMigrate(t, key, prefix)
	require.Error(t, err, "migrate must refuse a migration over the global volume cap: %s", out)
	var quota *cost.VolumeQuotaExceededError
	assert.True(t, errors.As(err, &quota), "want a VolumeQuotaExceededError, got %v", err)
	assert.Empty(t, e.keys(t, prefix), "nothing may be written over the cap")

	out, err = e.runMigrate(t, key, prefix, "--ignore-budget")
	require.NoError(t, err, "--ignore-budget skips the check: %s", out)
	assert.NotEmpty(t, e.keys(t, prefix))
}

// TestMigrate_ProjectBudgetGatesAndRecords: --project attributes the
// migration's volume to a project, and the next migration over the quota is
// refused.
func TestMigrate_ProjectBudgetGatesAndRecords(t *testing.T) {
	e := newUploadEmulator(t)
	useBudgetStore(t)
	runBudgetCmd(t, "set", "migproj", "--volume", "1")
	key := fmt.Sprintf("legacy/proj-%d.tar.gz", time.Now().UnixNano())
	putLegacyArchive(t, e, key, migrateSource("proj"))

	out, err := e.runMigrate(t, key, fmt.Sprintf("migrate-proj-a-%d", time.Now().UnixNano()), "--project", "migproj")
	require.NoError(t, err, out)
	// The extracted files' bytes, as upload records its source's.
	want := 2 * float64(len("cargoship-test proj ")+64<<10) / (1 << 30)
	assert.InDelta(t, want, recordedVolumeGB(t, "migproj"), 1e-9, "a completed migration must be recorded against its project")

	runBudgetCmd(t, "set", "migproj", "--volume", tinyGB)
	prefix := fmt.Sprintf("migrate-proj-b-%d", time.Now().UnixNano())
	_, err = e.runMigrate(t, key, prefix, "--project", "migproj")
	var quota *cost.VolumeQuotaExceededError
	require.True(t, errors.As(err, &quota), "want a VolumeQuotaExceededError, got %v", err)
	assert.Equal(t, "migproj", quota.ProjectID)
	assert.Empty(t, e.keys(t, prefix))
}

// TestMigrate_UnbudgetedCreatesNoStore: with no budget store and no
// --project, a migration records nothing and creates no store.
func TestMigrate_UnbudgetedCreatesNoStore(t *testing.T) {
	e := newUploadEmulator(t)
	useBudgetStore(t)
	key := fmt.Sprintf("legacy/nostore-%d.tar.gz", time.Now().UnixNano())
	putLegacyArchive(t, e, key, migrateSource("nostore"))

	out, err := e.runMigrate(t, key, fmt.Sprintf("migrate-nostore-%d", time.Now().UnixNano()))
	require.NoError(t, err, out)
	_, statErr := os.Stat(os.Getenv("CARGOSHIP_BUDGET_STORE"))
	assert.True(t, errors.Is(statErr, os.ErrNotExist), "an unbudgeted migration must not create a budget store")
}
