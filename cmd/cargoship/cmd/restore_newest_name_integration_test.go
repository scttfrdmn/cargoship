//go:build integration

package cmd

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestRestore_CaseOnlyPairAcrossVersions pins #1433's CLI half: a file renamed
// only in case between two syncs (Readme.md, then README.md) leaves both names
// in the effective manifest, since a sync without --track-deletes records no
// deletion. On a destination that ignores case, restore used to keep the
// newer name, leave the older out and exit 0. It is now refused before
// anything is written, and --newest-name-wins restores the newer one.
//
// #2703: of a source that ignores case, the newer name hides the older one
// (TestSync_ARenameOnlyInCaseLeavesHEADOneName), so the source here keeps
// case, as a Linux source restored to macOS does, or records nothing, as
// each version before v0.54.0.
func TestRestore_CaseOnlyPairAcrossVersions(t *testing.T) {
	sourceKeepsCase(t)
	e := newUploadEmulator(t)
	src := writeSourceTree(t, map[string]string{
		"Readme.md": "cargoship-test 1433 readme v1\n", "keep.txt": "cargoship-test 1433 keep\n",
	})
	require.NoError(t, e.sync(t, src, "case1433"))
	require.NoError(t, os.Remove(filepath.Join(src, "Readme.md")))
	newer := filepath.Join(src, "README.md")
	require.NoError(t, os.WriteFile(newer, []byte("cargoship-test 1433 readme v2, renamed\n"), 0o600))
	later := time.Now().Add(time.Minute)
	require.NoError(t, os.Chtimes(newer, later, later))
	require.NoError(t, e.sync(t, src, "case1433"))

	ms, unreadable, err := listUploadManifestsChecked(context.Background(), e.s3, e.kms, e.bucket, "case1433")
	require.NoError(t, err)
	require.Empty(t, unreadable)
	require.Len(t, ms, 2)
	sort.Slice(ms, func(i, j int) bool { return ms[i].VersionOrdinal < ms[j].VersionOrdinal })
	url := "s3://" + e.bucket + "/case1433/uploads/" + ms[1].UploadID

	dest := t.TempDir()
	if !ignoresCase(t, dest) {
		t.Skip("the destination filesystem is case-sensitive, so both names restore")
	}

	out, err := runOut(t, NewRestoreCmd(), url, dest, "--all", "--region", testRegion)
	require.Error(t, err, "a restore that leaves a file out exited 0: %s", out)
	assert.True(t, errors.Is(err, manifest.ErrSupersededNames), "%v", err)
	assert.Contains(t, err.Error(), "--newest-name-wins")
	entries, rerr := os.ReadDir(dest)
	require.NoError(t, rerr)
	assert.Empty(t, entries, "nothing may be written before the refusal")

	out, err = runOut(t, NewRestoreCmd(), url, dest, "--all", "--region", testRegion, "--newest-name-wins")
	require.NoError(t, err, out)
	assert.Contains(t, out, "Older names kept out: 1")
	got, rerr := os.ReadFile(filepath.Join(dest, "README.md"))
	require.NoError(t, rerr)
	assert.Equal(t, "cargoship-test 1433 readme v2, renamed\n", string(got), "the newer version's file wins")
	names, rerr := os.ReadDir(dest)
	require.NoError(t, rerr)
	var listed []string
	for _, n := range names {
		listed = append(listed, n.Name())
	}
	assert.ElementsMatch(t, []string{"README.md", "keep.txt"}, listed)
}

// ignoresCase reports whether the filesystem holding dir treats names that
// differ only in case as one.
func ignoresCase(t *testing.T, dir string) bool {
	t.Helper()
	p := filepath.Join(dir, "cargoship-case-probe")
	require.NoError(t, os.WriteFile(p, nil, 0o600))
	defer func() { require.NoError(t, os.Remove(p)) }()
	_, err := os.Stat(filepath.Join(dir, "CARGOSHIP-CASE-PROBE"))
	return err == nil
}
