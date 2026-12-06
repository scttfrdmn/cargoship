package pipeline

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// chain1723 is a dataset of two versions of the tree in src: v1 a full
// upload of a.txt and b.txt, v2 an incremental one after a.txt changed,
// which records only a.txt. It returns v2 and a fetcher for v1.
func chain1723(t *testing.T, src string) (*manifest.Manifest, manifest.ChainFetcher) {
	t.Helper()
	entry := func(name, chunkKey string) manifest.FileEntry {
		t.Helper()
		p := filepath.Join(src, name)
		fi, err := os.Stat(p)
		require.NoError(t, err)
		return manifest.FileEntry{Path: p, Size: fi.Size(), ModTime: fi.ModTime(), ContentHash: md5Of(t, p), S3Key: chunkKey}
	}
	writeFile(t, src, "a.txt", "cargoship-test 1723 a v1\n")
	writeFile(t, src, "b.txt", "cargoship-test 1723 b\n")
	v1 := &manifest.Manifest{Version: "2.0", UploadID: "v1", SourcePath: src, DatasetID: "v1", VersionOrdinal: 1,
		Files: []manifest.FileEntry{entry("a.txt", "uploads/v1/shard-0/chunk-0.tar.zst"), entry("b.txt", "uploads/v1/shard-0/chunk-0.tar.zst")}}

	writeFile(t, src, "a.txt", "cargoship-test 1723 a v2, longer\n")
	v2 := &manifest.Manifest{Version: "2.0", UploadID: "v2", SourcePath: src, DatasetID: "v1", VersionOrdinal: 2,
		PreviousManifestID: "v1", Files: []manifest.FileEntry{entry("a.txt", "uploads/v2/shard-0/chunk-0.tar.zst")}}
	fetch := func(_ context.Context, id string) (*manifest.Manifest, error) {
		if id == "v1" {
			return v1, nil
		}
		return nil, fmt.Errorf("no upload %s", id)
	}
	return v2, fetch
}

// TestChainIncrementalScanner_IndexesTheEffectiveFileSet pins #1723: an
// incremental version records only what changed in it, and
// NewIncrementalScanner indexed only the --prev-manifest version's own files,
// so a file unchanged since an earlier version was taken for a new one and
// uploaded again. NewChainIncrementalScanner indexes the version's effective
// file set, its chain merged as restore merges it: with nothing changed since
// v2, a v3 has nothing to upload.
func TestChainIncrementalScanner_IndexesTheEffectiveFileSet(t *testing.T) {
	src := t.TempDir()
	v2, fetch := chain1723(t, src)

	sc, err := NewChainIncrementalScanner(context.Background(), v2, fetch, "")
	require.NoError(t, err)
	files, err := sc.FilterFiles(src)
	require.NoError(t, err)
	assert.Empty(t, files, "nothing changed since v2, so nothing is uploaded")
	assert.Equal(t, int64(2), sc.Stats().FilesSkipped)

	// A change since v1 that v2 didn't record is still a change.
	writeFile(t, src, "b.txt", "cargoship-test 1723 b, changed since v1\n")
	sc, err = NewChainIncrementalScanner(context.Background(), v2, fetch, "")
	require.NoError(t, err)
	files, err = sc.FilterFiles(src)
	require.NoError(t, err)
	assert.Equal(t, []string{"b.txt"}, files)
}

// TestChainIncrementalScanner_AnUnreadableChain: a chain that can't be
// resolved is an error, for the caller to decide on; it isn't the version's
// own files alone, which would upload more than the change set.
func TestChainIncrementalScanner_AnUnreadableChain(t *testing.T) {
	src := t.TempDir()
	v2, _ := chain1723(t, src)
	denied := errors.New("AccessDenied")
	_, err := NewChainIncrementalScanner(context.Background(), v2, func(context.Context, string) (*manifest.Manifest, error) {
		return nil, denied
	}, "")
	require.Error(t, err)
	assert.ErrorIs(t, err, denied)
	assert.ErrorContains(t, err, "v2")

	_, err = NewChainIncrementalScanner(context.Background(), nil, nil, "")
	assert.Error(t, err)
}

// TestChainIncrementalScanner_AFullVersion: a version with no parent is its
// own effective file set, and needs no fetcher.
func TestChainIncrementalScanner_AFullVersion(t *testing.T) {
	src := t.TempDir()
	v2, fetch := chain1723(t, src)
	v1, err := fetch(context.Background(), "v1")
	require.NoError(t, err)
	writeFile(t, src, "a.txt", "cargoship-test 1723 a v1\n")
	_ = v2

	sc, err := NewChainIncrementalScanner(context.Background(), v1, nil, "")
	require.NoError(t, err)
	files, err := sc.FilterFiles(src)
	require.NoError(t, err)
	assert.Empty(t, files)
}
