package manifest

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// pathTypesManifest is one chunk holding paths, each a file.
func pathTypesManifest(t *testing.T, paths ...string) (*Manifest, *mockS3Client) {
	t.Helper()
	const key = "uploads/u/shard-0/chunk-0.tar.zst"
	m := &Manifest{
		Version: ManifestVersion, UploadID: "path-types", CreatedAt: time.Now(),
		Bucket: "test-bucket", CompressionType: "zstd",
		Chunks: []ChunkEntry{{ID: 0, S3Key: key}},
	}
	for _, p := range paths {
		m.Files = append(m.Files, FileEntry{Path: p, Size: 40, ChunkID: 0, S3Key: key, ObjectETag: "e", Mode: new(uint32(0o644))})
	}
	return m, &mockS3Client{chunks: map[string][]byte{key: buildZstdTar(t, m.Files)}}
}

// TestBatchRestore_AFileOtherFilesRestoreUnder pins #2235 item 1: a
// manifest holding a file and other files under it (PathTypeCollisions,
// #2195) passed the collision check, and the restore wrote one of them and
// failed the other partway, after fetching its chunk. It is refused now, as
// a whole, before anything is fetched or written, and so is RestoreRefusal,
// which a restore from Glacier asks before it requests a retrieval.
func TestBatchRestore_AFileOtherFilesRestoreUnder(t *testing.T) {
	paths := []string{"src/data", "src/data/sub/b.txt", "src/data/a.txt", "src/other.txt"}
	m, client := pathTypesManifest(t, paths...)
	dest := t.TempDir()
	se := NewSelectiveExtractor(m, client, 0)

	_, err := se.BatchRestore(restoreCtx(t), paths, dest)
	require.ErrorIs(t, err, ErrOutputCollision)
	assert.Contains(t, err.Error(), "1 output path collision(s)")
	assert.Contains(t, err.Error(), "src/data restores as a file at "+filepath.FromSlash("src/data")+", and 2 other file(s) restore under it "+
		"(src/data/a.txt among them)")
	assert.Contains(t, err.Error(), "restore them to separate directories")
	assert.NotContains(t, err.Error(), "ignores case", "the destination's folding made no pair")
	assert.Empty(t, client.requested, "refused before any fetch")
	assert.Empty(t, dirEntries(t, dest), "and before anything is written")
	assert.ErrorIs(t, se.RestoreRefusal(restoreCtx(t), paths, dest), ErrOutputCollision,
		"and refused so before a Glacier retrieval is requested")

	t.Run("each file with others under it is one collision", func(t *testing.T) {
		paths := []string{"src/data", "src/data/sub", "src/data/sub/b.txt"}
		m, client := pathTypesManifest(t, paths...)
		_, err := NewSelectiveExtractor(m, client, 0).BatchRestore(restoreCtx(t), paths, t.TempDir())
		require.ErrorIs(t, err, ErrOutputCollision)
		assert.Contains(t, err.Error(), "2 output path collision(s)")
		assert.Contains(t, err.Error(), "src/data restores as a file at "+filepath.FromSlash("src/data")+", and 2 other file(s) restore under it")
		assert.Contains(t, err.Error(), "src/data/sub restores as a file at "+filepath.FromSlash("src/data/sub")+", and 1 other file(s) restore under it")
		assert.Empty(t, client.requested)
	})

	for _, sel := range [][]string{
		{"src/data", "src/other.txt"},
		{"src/data/a.txt", "src/data/sub/b.txt", "src/other.txt"},
	} {
		t.Run("a selection of one side restores", func(t *testing.T) {
			dest := t.TempDir()
			stats, err := NewSelectiveExtractor(m, client, 0).BatchRestore(restoreCtx(t), sel, dest)
			require.NoError(t, err)
			assert.EqualValues(t, len(sel), stats.Restored, "%v", sel)
			assert.Len(t, dirEntries(t, dest), len(sel))
		})
	}

	t.Run("--flatten restores each under its basename", func(t *testing.T) {
		dest := t.TempDir()
		stats, err := NewSelectiveExtractor(m, client, 0).SetFlatten(true).BatchRestore(restoreCtx(t), paths, dest)
		require.NoError(t, err)
		assert.EqualValues(t, len(paths), stats.Restored)
		assert.ElementsMatch(t, []string{"data", "a.txt", "b.txt", "other.txt"}, dirEntries(t, dest))
	})
}

// TestOutputCollisions_AFileOtherFilesRestoreUnder pins #2235 item 1 on a
// destination that folds names: a file and a directory of another file's
// path are one path there when it opens them as one, and the refusal names
// the folding then. A file never stored (#902) fails on its own, so it holds
// no directory.
func TestOutputCollisions_AFileOtherFilesRestoreUnder(t *testing.T) {
	entries := func(m *Manifest) []*FileEntry {
		out := make([]*FileEntry, len(m.Files))
		for i := range m.Files {
			out[i] = &m.Files[i]
		}
		return out
	}
	dest := t.TempDir()
	m, _ := pathTypesManifest(t, "src/Data", "src/data/a.txt")
	se := NewSelectiveExtractor(m, nil, 0)

	_, _, err := se.outputCollisions(dest, entries(m), true, false, nil, assumedAnswers{})
	require.ErrorIs(t, err, ErrOutputCollision)
	assert.Contains(t, err.Error(), "src/Data restores as a file at "+filepath.FromSlash("src/Data")+", and 1 other file(s) restore under it "+
		"(src/data/a.txt among them)")
	assert.Contains(t, err.Error(), "the destination filesystem ignores case")
	_, _, err = se.outputCollisions(dest, entries(m), false, false, nil, assumedAnswers{})
	assert.NoError(t, err, "two paths on a destination that keeps case")

	t.Run("when the probe that asks failed, the refusal says so", func(t *testing.T) {
		probeErr := errors.New("probe: read-only file system")
		se := NewSelectiveExtractor(m, nil, 0)
		se.caseProbe = func(*os.Root) (bool, error) { return true, probeErr }
		se.normProbe = func(*os.Root) (bool, error) { return false, nil }
		root, err := os.OpenRoot(dest)
		require.NoError(t, err)
		defer func() { _ = root.Close() }()
		_, _, err = se.collisionsProbing(root, dest, entries(m), nil)
		require.ErrorIs(t, err, ErrOutputCollision)
		assert.ErrorIs(t, err, ErrProbeFailed)
		assert.Contains(t, err.Error(), "is assumed to ignore case")
	})

	t.Run("a file never stored", func(t *testing.T) {
		m, _ := pathTypesManifest(t, "src/data", "src/data/a.txt")
		m.Files[0].S3Key = ""
		_, _, err := NewSelectiveExtractor(m, nil, 0).outputCollisions(dest, entries(m), false, false, nil, assumedAnswers{})
		assert.NoError(t, err)
	})
}

// TestShortAliasPairs_GroupsNamesAsNTFSDoes pins #2235 item 2: the names of
// a directory were grouped lower-cased (strings.ToLower), which maps the
// Kelvin sign to k and İ to i. NTFS keeps each pair apart (#2192), so two
// directories were taken for one, and a pair of names across them refused a
// restore NTFS writes, and of two names of one directory one was dropped,
// with any alias it may have. They are grouped by NTFS's upcase now.
func TestShortAliasPairs_GroupsNamesAsNTFSDoes(t *testing.T) {
	for _, c := range []struct {
		name    string
		outputs map[string]string
		want    [][2]storedName
	}{
		{"directories the Kelvin sign and k", map[string]string{
			"/src/\u212A/LongFileName.txt": "\u212A/LongFileName.txt",
			"/src/k/LONGFI~1.TXT":          "k/LONGFI~1.TXT",
		}, nil},
		{"directories İ and i", map[string]string{
			"/src/İ/LongFileName.txt": "İ/LongFileName.txt",
			"/src/i/LONGFI~1.TXT":     "i/LONGFI~1.TXT",
		}, nil},
		{"directories K and k", map[string]string{
			"/src/K/LongFileName.txt": "K/LongFileName.txt",
			"/src/k/LONGFI~1.TXT":     "k/LONGFI~1.TXT",
		}, [][2]storedName{{{"LONGFI~1.TXT", "/src/k/LONGFI~1.TXT"}, {"LongFileName.txt", "/src/K/LongFileName.txt"}}}},
		{"a name beside its Kelvin-sign twin", map[string]string{
			"/src/kelvinfile.txt":      "kelvinfile.txt",
			"/src/\u212Aelvinfile.txt": "\u212Aelvinfile.txt",
			"/src/_ELVIN~1.TXT":        "_ELVIN~1.TXT",
		}, [][2]storedName{{{"_ELVIN~1.TXT", "/src/_ELVIN~1.TXT"}, {"\u212Aelvinfile.txt", "/src/\u212Aelvinfile.txt"}}}},
	} {
		assert.Equal(t, c.want, shortAliasPairs(c.outputs), c.name)
	}
}
