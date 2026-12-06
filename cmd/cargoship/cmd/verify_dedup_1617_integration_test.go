//go:build integration

package cmd

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestVerifyDeep_DuplicateWhoseOriginalChangedLater pins #1617: with
// --enable-dedup, b.txt is a duplicate of a.txt in v1. v2 changes a.txt, so
// in v2's chain the duplicate is the only entry naming v1's chunk. verify
// --deep read only the chunks non-duplicate entries name and reported b.txt
// MISSING, a false FAIL, while restore wrote it byte-identical.
func TestVerifyDeep_DuplicateWhoseOriginalChangedLater(t *testing.T) {
	e := newUploadEmulator(t)
	const same = "cargoship-test 1617 the same content in two files\n"
	src := writeSourceTree(t, map[string]string{"a.txt": same, "b.txt": same})
	const prefix = "dedup-changed-1617"

	out, err := e.upload(t, src, prefix, "--enable-dedup", "--direct-upload=false")
	require.NoError(t, err, out)
	v1 := e.newUploadID(t, prefix)
	prev1 := e.prevManifestFile(t, prefix, v1)
	touchFile(t, src, "a.txt", "cargoship-test 1617 a, version two\n", time.Now().Add(-time.Hour))
	out, err = e.upload(t, src, prefix, "--incremental", "--prev-manifest", prev1, "--enable-dedup", "--direct-upload=false")
	require.NoError(t, err, out)
	v2 := e.newUploadID(t, prefix, v1)

	url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + v2
	out, err = runOut(t, NewVerifyCmd(), url, "--region", testRegion, "--deep")
	require.NoError(t, err, "verify --deep failed an archive that restores intact:\n%s", out)
	assert.NotContains(t, out, "MISSING")

	dest := t.TempDir()
	out, err = runOut(t, NewRestoreCmd(), url, dest, "--region", testRegion, "--all")
	require.NoError(t, err, out)
	got, err := os.ReadFile(filepath.Join(dest, "b.txt"))
	require.NoError(t, err)
	assert.Equal(t, same, string(got), "restore writes the duplicate intact")
}
