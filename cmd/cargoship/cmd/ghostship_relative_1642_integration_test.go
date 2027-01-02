//go:build integration

package cmd

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifestcache"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
)

// TestGhostshipRun_RelativeWatchPathIsAbsolute pins #1642 item 3: a relative
// watch path, `ghostship run data S3_URL` or a config's watch path "data",
// went to the cycle as written. The manifest recorded a relative source_path,
// whose dataset match (samePath) then depended on the working directory, and
// the manifest cache was keyed on the relative text, which doesn't: another
// directory's "data" read this one's cache entry. The cycle now backs the
// watch path up by its absolute path, as sync does, so the manifest and the
// cache key name the directory itself.
func TestGhostshipRun_RelativeWatchPathIsAbsolute(t *testing.T) {
	e := newUploadEmulator(t)
	parent, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	src := filepath.Join(parent, "data")
	require.NoError(t, os.MkdirAll(src, 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(src, "a.txt"), []byte("cargoship-test 1642\n"), 0o600))
	cfg := filepath.Join(t.TempDir(), "box.yaml")
	require.NoError(t, os.WriteFile(cfg, []byte(floored("id: w1\nversion: 1\ns3_config:\n  bucket: "+e.bucket+
		"\nwatch_paths:\n  - path: data\n")), 0o600))
	t.Chdir(parent)

	for _, tc := range []struct {
		name   string
		args   []string
		prefix string // the writer's data prefix
	}{
		{"SOURCE_DIR S3_URL", []string{"data", "s3://" + e.bucket + "/rel"}, pipeline.WriterPrefix("rel", "w1")},
		// Read, so cleaned: no "/./" in the recorded path.
		{"SOURCE_DIR S3_URL as ./data", []string{"./data", "s3://" + e.bucket + "/rel-dot"}, pipeline.WriterPrefix("rel-dot", "w1")},
		{"a config's watch path", []string{"--config", cfg}, pipeline.WriterPrefix("", "w1")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cache := t.TempDir()
			args := append(append([]string{"run"}, tc.args...), "--writer-id", "w1", "--once", "--ignore-budget",
				"--region", testRegion, "--manifest-cache-dir", cache)
			out, err := runGhostship(t, args...)
			require.NoError(t, err, out)

			versions := deletionTestVersions(t, e, tc.prefix)
			require.Len(t, versions, 1)
			assert.Equal(t, src, versions[0].SourcePath, "the manifest records the watch path's directory, absolute")

			store, err := manifestcache.NewStore(cache)
			require.NoError(t, err)
			_, err = store.Load(manifestcache.Key{Bucket: e.bucket, Prefix: tc.prefix, SourcePath: src, WriterID: "w1"}, time.Hour)
			assert.NoError(t, err, "the manifest cache is keyed on the absolute path")
		})
	}
}
