package manifestcache

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestLoadRewrites_Bounds: a record is read up to maxRewritesBytes, and one
// larger is refused, as a LastScan larger than its bound is (#1758 round
// 5), without being taken in whole. SaveRewrites doesn't write one
// LoadRewrites would refuse.
func TestLoadRewrites_Bounds(t *testing.T) {
	s, err := NewStore(t.TempDir())
	require.NoError(t, err)
	k := Key{Bucket: "b", Prefix: "writers/w1", SourcePath: "/data", WriterID: "w1"}

	require.NoError(t, os.WriteFile(s.RewritesPath(k), []byte(strings.Repeat(" ", maxRewritesBytes+1)), 0o600))
	_, err = s.LoadRewrites(k)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "larger than")
	assert.Contains(t, err.Error(), s.RewritesPath(k), "it names the record")

	objects := make([]string, 0, maxRewritesBytes/64+1)
	for i := range cap(objects) {
		objects = append(objects, "writers/w1/uploads/20261207-0000000000000001/shard-0/chunk-"+strconv.Itoa(i)+".tar.zst")
	}
	err = s.SaveRewrites(k, []Rewrite{{UploadID: "20261207-0000000000000001", At: time.Now(), Objects: objects}})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "more than")
}

// TestRewrites_ADirectoryAtThePath: a directory at the record's path isn't
// read as one, and a clear that can't remove it names the path, so the
// cycle can say where it is (#1758 round 5).
func TestRewrites_ADirectoryAtThePath(t *testing.T) {
	s, err := NewStore(t.TempDir())
	require.NoError(t, err)
	k := Key{Bucket: "b", Prefix: "writers/w1", SourcePath: "/data", WriterID: "w1"}
	require.NoError(t, os.MkdirAll(filepath.Join(s.RewritesPath(k), "stuck"), 0o700))

	_, err = s.LoadRewrites(k)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not a regular file")
	err = s.SaveRewrites(k, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), s.RewritesPath(k))
}

// TestDelete_RemovesEverythingForTheKey: Delete removes a source's entry,
// its LastScan and that record's lock, and its Rewrites (#1758 round 5),
// and leaves another source's alone.
func TestDelete_RemovesEverythingForTheKey(t *testing.T) {
	s, err := NewStore(t.TempDir())
	require.NoError(t, err)
	k := Key{Bucket: "b", Prefix: "writers/w1", SourcePath: "/data", WriterID: "w1"}
	other := Key{Bucket: "b", Prefix: "writers/w1", SourcePath: "/other", WriterID: "w1"}
	for _, key := range []Key{k, other} {
		m := &manifest.Manifest{UploadID: "20261207-0000000000000001", Bucket: "b", Prefix: "writers/w1",
			CreatedAt: time.Now(), DatasetID: "20261207-0000000000000001", VersionOrdinal: 1}
		require.NoError(t, s.Save(key, m, "0.52.0"))
		require.NoError(t, s.UpdateLastScan(key, func(LastScan, bool) (LastScan, bool) {
			return LastScan{Key: key, Files: 2, At: time.Now(), Anchor: 2, AnchorAt: time.Now()}, true
		}))
		require.NoError(t, s.SaveRewrites(key, []Rewrite{{UploadID: "v1", At: time.Now(), Objects: []string{"o"}}}))
	}
	paths := func(key Key) []string {
		return []string{filepath.Join(s.dir, key.filename()), s.entryLockPath(key), s.LastScanPath(key), s.lastScanLockPath(key),
			s.RewritesPath(key)}
	}
	for _, p := range paths(k) {
		require.FileExists(t, p)
	}

	require.NoError(t, s.Delete(k))
	for _, p := range paths(k) {
		assert.NoFileExists(t, p)
	}
	for _, p := range paths(other) {
		assert.FileExists(t, p, "another source's are kept")
	}
	require.NoError(t, s.Delete(k), "deleting what isn't there is no error")
}
