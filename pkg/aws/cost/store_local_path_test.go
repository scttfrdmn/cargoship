package cost

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// TestNewStoreForSpec_LocalPath pins #1317 in the store: a local-path spec
// selected the local store, which ignored the path and used
// CARGOSHIP_BUDGET_STORE or the default file.
func TestNewStoreForSpec_LocalPath(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_DATA_HOME", filepath.Join(dir, "xdg"))
	envPath := filepath.Join(dir, "env.json")
	t.Setenv(budgetStoreEnvOverride, envPath)
	path := filepath.Join(dir, "named", "b.json")

	assert.False(t, StoreExists(path), "nothing written at the named path yet")
	store, err := newStoreForSpec(context.Background(), path, aws.Config{})
	require.NoError(t, err)
	require.NoError(t, store.Save(LedgerState{
		Version:        StoreVersion,
		ProjectBudgets: map[string]config.ProjectBudget{"p": {ProjectID: "p", MaxBudget: 7}},
	}, ""))

	assert.FileExists(t, path, "the spec's path is the store file")
	assert.NoFileExists(t, envPath, "the env var's file is not the named store")
	assert.NoFileExists(t, filepath.Join(dir, "xdg", "cargoship", "budgets.json"), "nor is the default file")
	assert.True(t, StoreExists(path))

	got, _, err := store.Load()
	require.NoError(t, err)
	assert.Equal(t, 7.0, got.ProjectBudgets["p"].MaxBudget)
}

// TestLocalStore_S3EnvIsNotAFilePath: CARGOSHIP_BUDGET_STORE=s3://... names
// the S3 store. The local copy kept alongside it was written to a relative
// path made from the URL (./s3:/bucket/prefix), wherever cargoship ran; it is
// the default local file.
func TestLocalStore_S3EnvIsNotAFilePath(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	xdg := filepath.Join(dir, "xdg")
	t.Setenv("XDG_DATA_HOME", xdg)
	t.Setenv(budgetStoreEnvOverride, "s3://team-bucket/budgets")

	require.NoError(t, localStore{}.Save(LedgerState{Version: StoreVersion}, ""))
	assert.NoDirExists(t, filepath.Join(dir, "s3:"), "the S3 URL is not a local path")
	assert.FileExists(t, filepath.Join(xdg, "cargoship", "budgets.json"))
}

// TestParseStoreSpec_UnsupportedScheme: a URL that isn't s3:// is refused,
// not taken as a local file named after it (#1317).
func TestParseStoreSpec_UnsupportedScheme(t *testing.T) {
	for _, spec := range []string{"gs://bucket/p", "S3://bucket/p", "file:///tmp/b.json", "https://example.com/b.json"} {
		_, _, _, err := parseStoreSpec(spec)
		assert.Error(t, err, "spec %q", spec)
	}
	for _, spec := range []string{"", "s3://b/p", filepath.Join(os.TempDir(), "b.json"), "relative/b.json"} {
		_, _, _, err := parseStoreSpec(spec)
		assert.NoError(t, err, "spec %q", spec)
	}
}
