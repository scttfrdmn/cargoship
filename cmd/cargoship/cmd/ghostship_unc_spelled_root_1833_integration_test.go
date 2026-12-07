//go:build integration

package cmd

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/pipeline"
)

// TestGhostshipRun_ARootSpelledWithTwoSlashesIsRecordedClean pins #1833's
// round-3 review. `ghostship run SOURCE_DIR` backs a watch path up by its
// path as given once it is absolute, so on POSIX `//Volumes/src`, which the
// OS reads as /Volumes/src, went into the manifest's source_path as given,
// with the files under it cleaned, /Volumes/src/a.txt. A reader that takes
// two leading slashes for a UNC path then found every file outside the root,
// and restore refused the dataset. The cycle now records the root cleaned.
func TestGhostshipRun_ARootSpelledWithTwoSlashesIsRecordedClean(t *testing.T) {
	if filepath.Separator != '/' {
		t.Skip("on Windows, two leading slashes are a UNC path")
	}
	e := newUploadEmulator(t)
	src, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	want := map[string]string{"a.txt": "cargoship-test 1833 a\n", "sub/b.txt": "cargoship-test 1833 b\n"}
	for rel, body := range want {
		p := filepath.Join(src, filepath.FromSlash(rel))
		require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o750))
		require.NoError(t, os.WriteFile(p, []byte(body), 0o600))
	}
	out, err := runGhostship(t, "run", "/"+src, "s3://"+e.bucket+"/unc", "--writer-id", "w1", "--once",
		"--ignore-budget", "--region", testRegion, "--manifest-cache-dir", t.TempDir())
	require.NoError(t, err, out)

	prefix := pipeline.WriterPrefix("unc", "w1")
	versions := deletionTestVersions(t, e, prefix)
	require.Len(t, versions, 1)
	assert.Equal(t, src, versions[0].SourcePath, "the root, cleaned")
	assertDatasetRestores(t, e, prefix, want)
}
