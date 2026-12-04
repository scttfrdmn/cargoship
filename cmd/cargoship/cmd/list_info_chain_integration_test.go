//go:build integration

package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"sort"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// twoSyncVersions syncs a three-file source under prefix, then changes one
// file and syncs again. It returns the URL of the second, incremental version,
// whose own manifest holds only the changed file.
func (e *uploadEmulator) twoSyncVersions(t *testing.T, prefix string, args ...string) (string, *manifest.Manifest) {
	t.Helper()
	src := writeSourceTree(t, map[string]string{
		"a.txt": "cargoship-test 1433 a v1\n", "b.txt": "cargoship-test 1433 b\n", "d/c.csv": "cargoship-test 1433 c\n",
	})
	require.NoError(t, e.sync(t, src, prefix, args...))
	p := filepath.Join(src, "a.txt")
	require.NoError(t, os.WriteFile(p, []byte("cargoship-test 1433 a v2, longer\n"), 0o600))
	later := time.Now().Add(time.Minute)
	require.NoError(t, os.Chtimes(p, later, later))
	require.NoError(t, e.sync(t, src, prefix, args...))

	ms, unreadable, err := listUploadManifestsChecked(context.Background(), e.s3, e.kms, e.bucket, prefix)
	require.NoError(t, err)
	require.Empty(t, unreadable)
	require.Len(t, ms, 2)
	sort.Slice(ms, func(i, j int) bool { return ms[i].VersionOrdinal < ms[j].VersionOrdinal })
	v2 := ms[1]
	require.NotEmpty(t, v2.PreviousManifestID, "the second sync must be incremental")
	require.EqualValues(t, 1, v2.TotalFiles, "the second version's own manifest holds only the changed file")
	return "s3://" + e.bucket + "/" + prefix + "/uploads/" + v2.UploadID, v2
}

// TestListInfo_IncrementalVersionShowsTheWholeDataset pins #1433: list and
// info read only an incremental version's own manifest, so for a sync's
// second version they reported its delta (one file) as the upload's files and
// "Dataset Statistics", with no word that it chains through another version;
// list --json's total_files said 1. #975 fixed download, shell and dvc only.
// list now resolves the chain, as restore and download do, and says what the
// version itself stores; info shows both.
func TestListInfo_IncrementalVersionShowsTheWholeDataset(t *testing.T) {
	for _, mode := range []string{"direct", "chunked"} {
		t.Run(mode, func(t *testing.T) {
			e := newUploadEmulator(t)
			var args []string
			if mode == "chunked" {
				// An encrypted manifest packs every file into chunks.
				args = []string{"--encrypt-manifest", "--kms-key-id", e.newKey(t)}
			}
			url, v2 := e.twoSyncVersions(t, "chain1433", args...)

			out, err := runOut(t, NewListCmd(), url, "--region", testRegion, "--verbose") // full paths
			require.NoError(t, err, out)
			assert.Contains(t, out, "Stats: 3 files", "list must count the whole dataset as of this version")
			for _, name := range []string{"a.txt", "b.txt", "c.csv"} {
				assert.Contains(t, out, name)
			}
			assert.Contains(t, out, "Incremental version 2", "list must say the version chains")
			assert.Contains(t, out, "this version itself stores 1 of them")

			var buf bytes.Buffer
			c := NewListCmd()
			c.SetArgs([]string{url, "--region", testRegion, "--json"})
			c.SetOut(&buf)
			c.SetErr(io.Discard)
			require.NoError(t, c.Execute())
			var r struct {
				TotalFiles   int64             `json:"total_files"`
				Incremental  bool              `json:"incremental"`
				VersionFiles int64             `json:"version_files"`
				Files        []json.RawMessage `json:"files"`
			}
			require.NoError(t, json.Unmarshal(buf.Bytes(), &r), buf.String())
			assert.EqualValues(t, 3, r.TotalFiles)
			assert.Len(t, r.Files, 3)
			assert.True(t, r.Incremental)
			assert.EqualValues(t, 1, r.VersionFiles)

			out, err = runOut(t, NewListCmd(), url, "--region", testRegion, "--verbose", "--pattern", "*.csv")
			require.NoError(t, err, out)
			assert.Contains(t, out, "c.csv", "a pattern filters the whole dataset, not the delta")

			out, err = runOut(t, NewInfoCmd(), url, "--region", testRegion)
			require.NoError(t, err, out)
			assert.Contains(t, out, "Whole Dataset:    3 files", "info must show the dataset as of this version")
			assert.Contains(t, out, "This Version:     1 files", "and what the version itself stores")
			assert.Contains(t, out, v2.PreviousManifestID, "and the version it builds on")
			assert.NotContains(t, out, "Dataset Statistics", "the version's own statistics are not the dataset's")
		})
	}
}
