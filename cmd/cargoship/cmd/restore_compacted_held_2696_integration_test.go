//go:build integration

package cmd

import (
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestRestore_ACompactedVersionBesideAFileNamedLikeAManifest pins #2696, 3
// with the v0.51.1 fixture of a dataset at archives//dataset whose prune
// compacted a version and merged the first's data.bin into it, under
// archives/dataset. A direct upload from v0.31.0 to v0.43.x to
// archives//dataset stored its files under archives/dataset too, at
// uploads/<id>/<path>, with no files/ directory, and its manifests under
// archives//dataset, so a source file at the top of its tree named
// manifest.json is stored where a dataset stored at archives/dataset keeps
// a manifest. No fixture of such an upload under a prefix path.Join changes
// exists, so the test stores that one file as such an upload did. The
// merged data.bin is refused, as nothing tells that object from a manifest
// by its name, before anything is read. The refusal said an upload's
// manifest is stored there; it names the object as one named like a
// manifest now, and says it may be such a file.
func TestRestore_ACompactedVersionBesideAFileNamedLikeAManifest(t *testing.T) {
	e := newUploadEmulator(t)
	prefix, ids := e.replayCleanedCompacted2689(t)
	const old = "20251101-a31d1e57a31d1e57"
	held := "archives/dataset/uploads/" + old + "/manifest.json"
	e.putObject(t, held, `{"name": "cargoship-test 2696", "version": "0.1.0"}`+"\n")
	url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + ids[2]
	wants := []string{
		"the files of upload " + ids[0] + " that version ",
		"under s3://" + e.bucket + "/archives/dataset/uploads/" + ids[0] + "/",
		"an object named like an upload's manifest is stored at s3://" + e.bucket + "/" + held + ", ",
		"a dataset stored at the prefix archives/dataset may own them",
		"it may instead be a file a direct upload from v0.31.0 to v0.43.x stored at the top of its source",
	}

	dest := t.TempDir()
	out, err := runOut(t, NewRestoreCmd(), url, dest, "--all", "--region", testRegion)
	require.Error(t, err, out)
	for _, want := range wants {
		assert.Contains(t, err.Error(), want)
	}
	assert.NotRegexp(t, notFound2689, err.Error(), "a bare 404")
	entries, rerr := os.ReadDir(dest)
	require.NoError(t, rerr)
	assert.Empty(t, entries, "the restore wrote a file")

	out, err = runOut(t, NewVerifyCmd(), url, "--deep", "--region", testRegion)
	require.Error(t, err, out)
	for _, want := range wants {
		assert.Contains(t, err.Error(), want, "verify --deep")
	}
}
