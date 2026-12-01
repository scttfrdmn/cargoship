package cost

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestStoreLocation_SameStore pins how #1330 compares a --store value with the
// store the gates enforce from: one S3 bucket and prefix, or one local file,
// however either is written; "" is the default file.
func TestStoreLocation_SameStore(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	t.Setenv("XDG_DATA_HOME", filepath.Join(dir, "xdg"))
	t.Setenv(budgetStoreEnvOverride, "")
	require.NoError(t, os.Unsetenv(budgetStoreEnvOverride))
	def := filepath.Join(dir, "xdg", "cargoship", "budgets.json")

	loc, err := StoreLocation("")
	require.NoError(t, err)
	assert.Equal(t, def, loc, `"" is the default store file`)
	loc, err = StoreLocation("s3://b")
	require.NoError(t, err)
	assert.Equal(t, "s3://b/.cargoship/", loc)
	_, err = StoreLocation("gs://b/x")
	assert.Error(t, err)

	for _, tc := range []struct {
		a, b string
		same bool
	}{
		{"", def, true},
		{"b.json", filepath.Join(dir, "b.json"), true},
		{"b.json", "c.json", false},
		{"s3://b/p", "s3://b/p/", true},
		{"s3://b", "s3://b/.cargoship", true},
		{"s3://b/p", "s3://b/q", false},
		{"s3://b/p", "s3://c/p", false},
		{"s3://b/p", "", false},
		{"gs://b/p", "gs://b/p", false},
	} {
		assert.Equal(t, tc.same, SameStore(tc.a, tc.b), "SameStore(%q, %q)", tc.a, tc.b)
	}
}
