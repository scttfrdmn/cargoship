//go:build integration

package cmd

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestRestoreCmd_RefusesBeforeAnyRetrieval pins #2128 through restore's and
// browse's RunE. A restore refused as a whole before it writes anything, here
// by the default policy for a file already at the destination (#915), was
// refused only when the extractor ran. For a chunk in Glacier, that is after
// its retrieval was requested, and paid for, and nothing was restored. The
// pre-flight both take (glacierPreflight) now refuses it first, with the same
// error, so no retrieval is requested, and the file there is kept.
func TestRestoreCmd_RefusesBeforeAnyRetrieval(t *testing.T) {
	for _, tc := range []struct {
		name string
		run  func(t *testing.T, s3URL, filePath, dest string) (string, error)
	}{
		{"restore", func(t *testing.T, s3URL, filePath, dest string) (string, error) {
			return runOut(t, NewRestoreCmd(), s3URL, dest, "--region", testRegion, "--file", filePath)
		}},
		{"browse", func(t *testing.T, s3URL, _, dest string) (string, error) {
			return runOut(t, newBrowseCmd(selectAllFiles), s3URL, dest, "--region", testRegion)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s3URL, filePath := seedFrozenArchive(t)
			proxy := newGlacierProxy(t)
			t.Setenv("AWS_ENDPOINT_URL", proxy.url)
			t.Setenv("AWS_ACCESS_KEY_ID", "test")
			t.Setenv("AWS_SECRET_ACCESS_KEY", "test")
			dest := t.TempDir()
			there := filepath.Join(dest, filepath.Base(filePath))
			require.NoError(t, os.WriteFile(there, []byte("the file there"), 0o600))

			out, err := tc.run(t, s3URL, filePath, dest)
			require.Error(t, err, out)
			assert.ErrorContains(t, err, "1 file(s) already exist at the destination and would be replaced", out)
			assert.Zero(t, proxy.restores.Load(), "RestoreObject requests sent (each one is a billed Glacier retrieval)")
			got, rerr := os.ReadFile(there)
			require.NoError(t, rerr)
			assert.Equal(t, "the file there", string(got))
			entries, rerr := os.ReadDir(dest)
			require.NoError(t, rerr)
			assert.Len(t, entries, 1, "nothing is left at the destination: %v", entries)
		})
	}
}
