package cmd

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// writePrevManifest saves m as a local manifest file for --prev-manifest.
func writePrevManifest(t *testing.T, m *manifest.Manifest) string {
	t.Helper()
	data, err := m.ToJSON()
	require.NoError(t, err)
	p := filepath.Join(t.TempDir(), "prev.json")
	require.NoError(t, os.WriteFile(p, data, 0o600))
	return p
}

// noFetch is a chain fetcher for predecessors that never need one.
func noFetch(context.Context, string) (*manifest.Manifest, error) {
	return nil, os.ErrNotExist
}

// anyLocation accepts every predecessor's location.
func anyLocation(context.Context, *manifest.Manifest) error { return nil }

// TestPlanIncremental pins #1002's plan: only new and changed files (a same-size
// edit counts), and the version joins the predecessor's dataset.
func TestPlanIncremental(t *testing.T) {
	src := t.TempDir()
	same := filepath.Join(src, "same.txt")
	edited := filepath.Join(src, "edited.txt")
	require.NoError(t, os.WriteFile(same, []byte("cargoship-test same"), 0o600))
	require.NoError(t, os.WriteFile(edited, []byte("enabled=fals"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(src, "new.txt"), []byte("cargoship-test new"), 0o600))
	sameInfo, err := os.Stat(same)
	require.NoError(t, err)
	editedInfo, err := os.Stat(edited)
	require.NoError(t, err)

	prev := &manifest.Manifest{UploadID: "u-prev", SourcePath: src, DatasetID: "ds-root", VersionOrdinal: 3,
		Files: []manifest.FileEntry{
			{Path: same, Size: sameInfo.Size(), ModTime: sameInfo.ModTime()},
			{Path: edited, Size: editedInfo.Size(), ModTime: editedInfo.ModTime().Add(-time.Hour)},
		}}
	plan, err := planIncremental(context.Background(), writePrevManifest(t, prev), src, noFetch, anyLocation)
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{"edited.txt", "new.txt"}, plan.files)
	assert.Equal(t, "u-prev", plan.prevUploadID)
	assert.Equal(t, "ds-root", plan.datasetID)
	assert.Equal(t, 4, plan.versionOrdinal)

	// A predecessor with no dataset identity is its own root (#521).
	prev.DatasetID, prev.VersionOrdinal = "", 0
	plan, err = planIncremental(context.Background(), writePrevManifest(t, prev), src, noFetch, anyLocation)
	require.NoError(t, err)
	assert.Equal(t, "u-prev", plan.datasetID)
	assert.Equal(t, 2, plan.versionOrdinal)
}

// TestPlanIncremental_ComparesTheChain pins #1723 in the plan: the tree is
// compared with the files of --prev-manifest's whole chain, so a file only an
// earlier version holds is unchanged. When the chain can't be read, the plan
// compares with --prev-manifest's own files and warns: it uploads that file
// again rather than fail.
func TestPlanIncremental_ComparesTheChain(t *testing.T) {
	src := t.TempDir()
	entry := func(name, body string) manifest.FileEntry {
		t.Helper()
		p := filepath.Join(src, name)
		require.NoError(t, os.WriteFile(p, []byte(body), 0o600))
		fi, err := os.Stat(p)
		require.NoError(t, err)
		// A stored entry: the chain's merge drops one with no S3Key (#902).
		return manifest.FileEntry{Path: p, Size: fi.Size(), ModTime: fi.ModTime(), S3Key: "chunks/" + name}
	}
	v1 := &manifest.Manifest{UploadID: "u-v1", SourcePath: src, DatasetID: "u-v1", VersionOrdinal: 1,
		Files: []manifest.FileEntry{entry("older.txt", "cargoship-test older")}}
	v2 := &manifest.Manifest{UploadID: "u-v2", SourcePath: src, DatasetID: "u-v1", VersionOrdinal: 2,
		PreviousManifestID: "u-v1", Files: []manifest.FileEntry{entry("same.txt", "cargoship-test same")}}
	fetchV1 := func(_ context.Context, id string) (*manifest.Manifest, error) {
		if id == v1.UploadID {
			return v1, nil
		}
		return nil, os.ErrNotExist
	}

	var warn bytes.Buffer
	plan, err := planIncrementalFrom(context.Background(), &warn, v2, src, fetchV1, anyLocation)
	require.NoError(t, err)
	assert.Empty(t, plan.files, "older.txt is unchanged since v1")
	assert.Empty(t, warn.String())

	plan, err = planIncrementalFrom(context.Background(), &warn, v2, src, noFetch, anyLocation)
	require.NoError(t, err, "a chain that can't be read is no failure")
	assert.Equal(t, []string{"older.txt"}, plan.files, "compared with v2's own files")
	assert.Contains(t, warn.String(), "read the versions upload u-v2 builds on")
	assert.Contains(t, warn.String(), "Comparing with the files upload u-v2 itself records instead")
	assert.Equal(t, "u-v1", plan.datasetID)
	assert.Equal(t, 3, plan.versionOrdinal)
}

// TestPlanIncremental_ScanErrorFails pins #1002: a scan that fails part-way
// used to proceed with the partial change list, silently dropping every change
// after the error.
func TestPlanIncremental_ScanErrorFails(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs POSIX permissions and a non-root user")
	}
	src := t.TempDir()
	locked := filepath.Join(src, "locked")
	require.NoError(t, os.MkdirAll(locked, 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(locked, "f.txt"), []byte("cargoship-test"), 0o600))
	require.NoError(t, os.Chmod(locked, 0))
	t.Cleanup(func() { _ = os.Chmod(locked, 0o750) })

	_, err := planIncremental(context.Background(), writePrevManifest(t, &manifest.Manifest{UploadID: "u", SourcePath: src}), src, noFetch, anyLocation)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "nothing was uploaded")

	_, err = planIncremental(context.Background(), filepath.Join(t.TempDir(), "missing.json"), src, noFetch, anyLocation)
	require.Error(t, err, "a missing previous manifest is an error")
}

// TestUploadCmd_IncrementalFlagPairing pins the usage errors: --incremental
// needs --prev-manifest, and --prev-manifest alone was silently ignored.
func TestUploadCmd_IncrementalFlagPairing(t *testing.T) {
	for _, args := range [][]string{
		{t.TempDir(), "s3://b/p", "--incremental"},
		{t.TempDir(), "s3://b/p", "--prev-manifest", "prev.json"},
	} {
		c := NewUploadCmd()
		c.SetArgs(args)
		c.SilenceUsage, c.SilenceErrors = true, true
		err := c.Execute()
		require.Error(t, err, "%v", args)
		assert.ErrorIs(t, err, ErrUsage, "%v", args)
	}
}
