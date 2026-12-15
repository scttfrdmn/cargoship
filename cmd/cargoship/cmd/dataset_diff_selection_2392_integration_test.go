//go:build integration

package cmd

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestDatasetDiff_UnreadableManifestsAndItsSelectors pins #2392 item 4. With
// a manifest under the prefix that can't be read, dataset diff refused HEAD
// saying "name a version that can be read with --version", a flag it doesn't
// take. And it refused an upload-ID selector the same way, as if it asked for
// the newest version, though an upload ID names one version, which an
// unreadable manifest of another upload can't be: such a selector, read, goes
// ahead with a warning now, as a version number does.
func TestDatasetDiff_UnreadableManifestsAndItsSelectors(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "ds2392"
	ds, v1, v2 := e.twoVersionsNewestUnreadable(t, prefix)
	base := "s3://" + e.bucket + "/" + prefix

	t.Run("HEAD names diff's own selectors", func(t *testing.T) {
		out, err := runOut(t, NewDatasetCmd(), "diff", base, "--dataset-id", ds, "--from", "1", "--region", testRegion)
		require.Error(t, err, out)
		assert.Contains(t, err.Error(), "--to: refusing to pick a version of dataset "+ds)
		assert.Contains(t, err.Error(), v2.UploadID, "the unreadable manifest is named")
		assert.NotContains(t, err.Error(), "--version", "dataset diff takes no --version")
		assert.Contains(t, err.Error(), "by its number or its upload ID")
	})

	t.Run("an upload ID that was read", func(t *testing.T) {
		out, err := runOut(t, NewDatasetCmd(), "diff", base, "--dataset-id", ds, "--from", "1", "--to", v1.UploadID,
			"--region", testRegion)
		require.NoError(t, err, out)
		assert.Contains(t, out, "could not be read", "it warns of the unreadable manifest")
		assert.Contains(t, out, v2.UploadID)
	})

	t.Run("the unreadable upload's ID", func(t *testing.T) {
		out, err := runOut(t, NewDatasetCmd(), "diff", base, "--dataset-id", ds, "--from", "1", "--to", v2.UploadID,
			"--region", testRegion)
		require.Error(t, err, out)
		assert.Contains(t, err.Error(), "it may be one of them", "the named upload may be the unreadable one")
		assert.Contains(t, err.Error(), v2.UploadID)
		assert.Equal(t, ExitError, ExitCode(err), "a selector that may name an unreadable upload is no usage error")
	})
}
