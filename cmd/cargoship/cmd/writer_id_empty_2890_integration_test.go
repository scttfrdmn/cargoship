//go:build integration

package cmd

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestWriterIDFlag_EmptyStoresInTheSingleWriterLayout pins #2890 against the
// emulator, as the issue reproduced it: with CARGOSHIP_WRITER_ID=w1, `upload
// SRC s3://b/wid --writer-id ""` stored under wid/writers/w1/, though the
// flag's help says "empty = single-writer layout". With the variable set,
// upload and sync refuse that now, exit 2, and store nothing (review round
// 1); with it unset they store under wid/ itself, and without the flag still
// under writers/w1/.
func TestWriterIDFlag_EmptyStoresInTheSingleWriterLayout(t *testing.T) {
	e := newUploadEmulator(t)
	t.Setenv("CARGOSHIP_WRITER_ID", "w1")
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 2890\n"})
	for _, tc := range []struct {
		name string
		run  func(prefix string, args ...string) (string, error)
	}{
		{"upload", func(prefix string, args ...string) (string, error) {
			return runOut(t, NewUploadCmd(), append([]string{src, "s3://" + e.bucket + "/" + prefix, "--region", testRegion,
				"--ignore-budget"}, args...)...)
		}},
		{"sync", func(prefix string, args ...string) (string, error) {
			return runOut(t, NewSyncCmd(), append([]string{src, "s3://" + e.bucket + "/" + prefix, "--region", testRegion,
				"--ignore-budget"}, args...)...)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := tc.run(tc.name+"-refused", "--writer-id", "")
			require.Error(t, err, "--writer-id \"\" with CARGOSHIP_WRITER_ID=w1 ran:\n%s", out)
			assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
			assert.Contains(t, err.Error(), `CARGOSHIP_WRITER_ID is set to "w1"`)
			assert.Empty(t, e.keys(t, tc.name+"-refused"), "a refused run stores nothing")

			t.Setenv("CARGOSHIP_WRITER_ID", "")
			out, err = tc.run(tc.name+"-empty", "--writer-id", "")
			require.NoError(t, err, out)
			keys := e.keys(t, tc.name+"-empty")
			require.NotEmpty(t, keys, out)
			for _, k := range keys {
				assert.False(t, strings.HasPrefix(k, tc.name+"-empty/writers/"),
					"--writer-id \"\" stored %s under CARGOSHIP_WRITER_ID's writers/<id>/", k)
			}

			t.Setenv("CARGOSHIP_WRITER_ID", "w1")
			out, err = tc.run(tc.name + "-env")
			require.NoError(t, err, out)
			keys = e.keys(t, tc.name+"-env")
			require.NotEmpty(t, keys, out)
			for _, k := range keys {
				assert.True(t, strings.HasPrefix(k, tc.name+"-env/writers/w1/"),
					"without --writer-id, CARGOSHIP_WRITER_ID is the writer id: %s", k)
			}
		})
	}
}
