//go:build integration

package cmd

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// ownFiles returns the source-relative paths upload id's own manifest
// records, sorted as stored.
func (e *uploadEmulator) ownFiles(t *testing.T, prefix, id string) []string {
	t.Helper()
	m, err := manifest.DownloadFromS3(context.Background(), e.s3, e.bucket, prefix, id)
	require.NoError(t, err)
	var rels []string
	for _, f := range m.Files {
		rels = append(rels, filepath.ToSlash(manifest.RelativeToSource(m.SourcePath, f.Path)))
	}
	return rels
}

// TestUpload_IncrementalComparesTheWholeChain pins #1723. `upload
// --incremental --prev-manifest vN` compared the tree with the files vN's own
// manifest records, which for an incremental version are only what changed in
// it. So a file unchanged since an earlier version was taken for a new one and
// uploaded again: with nothing changed since v2, v3 recorded b.txt, which only
// v1 holds. The scan now compares with the files of the whole chain, merged as
// restore merges them.
func TestUpload_IncrementalComparesTheWholeChain(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "incremental-chain-1723"
	src := t.TempDir()
	write := func(name, body string) {
		t.Helper()
		require.NoError(t, os.WriteFile(filepath.Join(src, name), []byte(body), 0o600))
	}
	write("a.txt", "cargoship-test 1723 a, v1\n")
	write("b.txt", "cargoship-test 1723 b\n")
	out, err := e.upload(t, src, prefix)
	require.NoError(t, err, out)
	v1 := e.newUploadID(t, prefix)

	write("a.txt", "cargoship-test 1723 a, v2 and longer\n")
	out, err = e.upload(t, src, prefix, "--incremental", "--prev-manifest", e.prevManifestFile(t, prefix, v1))
	require.NoError(t, err, out)
	v2 := e.newUploadID(t, prefix, v1)
	require.Equal(t, []string{"a.txt"}, e.ownFiles(t, prefix, v2), "v2 records its change alone")

	// Nothing changed since v2.
	out, err = e.upload(t, src, prefix, "--incremental", "--prev-manifest", e.prevManifestFile(t, prefix, v2), "--json")
	require.NoError(t, err, out)
	var res struct {
		UploadID  string `json:"upload_id"`
		Unchanged bool   `json:"unchanged"`
	}
	start := strings.LastIndex(out, "{\n  \"upload_id\"")
	require.GreaterOrEqual(t, start, 0, "the JSON result is printed:\n%s", out)
	require.NoError(t, json.Unmarshal([]byte(out[start:]), &res), out)
	assert.True(t, res.Unchanged, "nothing changed since v2, so nothing is uploaded:\n%s", out)
	assert.Empty(t, res.UploadID)
	assert.ElementsMatch(t, []string{v1, v2}, uploadIDs(e.keys(t, prefix), prefix), "no version is written")

	// A change to the file only v1 holds is uploaded alone.
	write("b.txt", "cargoship-test 1723 b, changed\n")
	out, err = e.upload(t, src, prefix, "--incremental", "--prev-manifest", e.prevManifestFile(t, prefix, v2))
	require.NoError(t, err, out)
	v3 := e.newUploadID(t, prefix, v1, v2)
	assert.Equal(t, []string{"b.txt"}, e.ownFiles(t, prefix, v3))
}
