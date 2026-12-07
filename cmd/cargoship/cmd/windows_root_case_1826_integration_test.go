//go:build integration

package cmd

import (
	"context"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
)

// TestReaders_AWindowsRootsCaseIsOneRoot pins #1826 end to end. `upload
// C:\Data` and then `upload c:\data --incremental` on it record one
// directory, spelled two ways: NTFS compares names without case, and
// GetFullPathName keeps the case the user typed. restore refused the chain
// as one of two source roots, and list and verify warned of it. Neither
// upload can run on POSIX, so each version is uploaded from a POSIX
// directory in direct mode, whose objects are read by key, and its manifest
// is rewritten as the Windows writer records it.
func TestReaders_AWindowsRootsCaseIsOneRoot(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	const prefix = "root-case-1826"
	a := writeSourceTree(t, map[string]string{"x.txt": "cargoship-test 1826 x, v1\n", "sub/y.txt": "cargoship-test 1826 y\n"})
	out, err := e.upload(t, a, prefix)
	require.NoError(t, err, out)
	v1 := e.newUploadID(t, prefix)
	asWindows := func(id, root string) *manifest.Manifest {
		t.Helper()
		m, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, id)
		require.NoError(t, err)
		require.Empty(t, m.Chunks, "a direct-mode upload, whose objects aren't found by name")
		for i := range m.Files {
			rel := manifest.RelativeToSource(m.SourcePath, m.Files[i].Path)
			m.Files[i].Path = root + `\` + strings.ReplaceAll(filepath.ToSlash(rel), "/", `\`)
		}
		m.SourcePath = root
		require.NoError(t, m.UploadToS3(ctx, e.s3, true))
		return m
	}
	first := asWindows(v1, `C:\Data`)

	b := writeSourceTree(t, map[string]string{"x.txt": "cargoship-test 1826 x, v2\n", "sub/y.txt": "cargoship-test 1826 y\n"})
	touchFile(t, b, "x.txt", "cargoship-test 1826 x, v2\n", time.Now().Add(time.Minute))
	const v2 = "20261207-1826000000000002"
	e.incrementalUpload(t, b, prefix, v2, func(cfg *pipeline.PipelineConfig) {
		cfg.SyncType, cfg.PreviousUploadID = manifest.SyncTypeIncremental, v1
		cfg.IncludeOnlyFiles = []string{"x.txt"}
		cfg.DatasetID, cfg.VersionOrdinal = first.DatasetID, 2
	})
	second := asWindows(v2, `c:\data`)
	require.Len(t, second.Files, 1)
	require.Equal(t, v1, second.PreviousManifestID)

	url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + v2
	dest := t.TempDir()
	out, err = runOut(t, NewRestoreCmd(), url, dest, "--all", "--region", testRegion)
	require.NoError(t, err, "a chain of one root, spelled two ways, restores:\n%s", out)
	assert.NotContains(t, out, "source roots", out)
	var got []string
	require.NoError(t, filepath.WalkDir(dest, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, err := filepath.Rel(dest, path)
		got = append(got, filepath.ToSlash(rel))
		return err
	}))
	sort.Strings(got)
	assert.Equal(t, []string{"sub/y.txt", "x.txt"}, got, "one tree under the destination:\n%s", out)
	if data, err := os.ReadFile(filepath.Join(dest, "x.txt")); assert.NoError(t, err) {
		assert.Equal(t, "cargoship-test 1826 x, v2\n", string(data), "the newer version's x.txt")
	}

	for name, c := range map[string]func() *cobra.Command{"list": NewListCmd, "verify": NewVerifyCmd} {
		out, err = runOut(t, c(), url, "--region", testRegion)
		require.NoError(t, err, "%s:\n%s", name, out)
		assert.NotContains(t, out, "source roots", "%s says nothing of two roots:\n%s", name, out)
	}
}
