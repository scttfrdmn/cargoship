package manifest

import (
	"bytes"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestProbes_NameWhatTheyCouldntRemove pins #2490: a restore's probes of
// whether its destination ignores case and Unicode normalization each
// create a file there and remove it. Under an ACL that lets a file be made
// there and none be removed, the remove failed, and the files were left
// there without a word. Each one left is now named, on the warnings, with
// why, whether BatchRestore, RestoreRefusal or a DVC export probed. The
// restore's file goes under data/, which the ACL doesn't cover, so the
// restore itself succeeds.
func TestProbes_NameWhatTheyCouldntRemove(t *testing.T) {
	const key = "uploads/u/shard-0/chunk-0.tar.zst"
	m := &Manifest{Version: ManifestVersion, Bucket: "b", CompressionType: "zstd", SourcePath: "/src",
		Chunks: []ChunkEntry{{ID: 0, S3Key: key}},
		Files:  []FileEntry{{Path: "/src/data/a.txt", Size: 64, ChunkID: 0, S3Key: key}}}
	targets := []string{"/src/data/a.txt"}

	for _, tc := range []struct {
		name  string
		probe func(t *testing.T, dest string, warn *bytes.Buffer)
		wrote string // what the probing call itself writes at dest, if anything
	}{
		{"BatchRestore", func(t *testing.T, dest string, warn *bytes.Buffer) {
			client := &mockS3Client{chunks: map[string][]byte{key: buildZstdTar(t, m.Files)}}
			se := NewSelectiveExtractor(m, client, 0)
			se.warn = warn
			stats, err := se.BatchRestore(restoreCtx(t), targets, dest)
			require.NoError(t, err)
			assert.Equal(t, int64(1), stats.Restored, "errors: %v", stats.Errors)
		}, "data"},
		{"RestoreRefusal", func(t *testing.T, dest string, warn *bytes.Buffer) {
			se := NewSelectiveExtractor(m, &mockS3Client{}, 0)
			se.warn = warn
			require.NoError(t, se.RestoreRefusal(t.Context(), targets, dest))
		}, "data"}, // the directory its check of the writes made, which the restore makes too
		{"a DVC export", func(t *testing.T, dest string, warn *bytes.Buffer) {
			// Two sidecars that a volume that ignores case takes as one, so
			// the export probes.
			_, _ = sharedSidecarManifest("/src/d/Data.csv", "/src/d/data.csv").GenerateDVCFiles(dest,
				&DVCGenerateOptions{warn: warn})
		}, "d"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dest := noRemoval2459(t)
			var warn bytes.Buffer
			tc.probe(t, dest, &warn)

			var left []string
			for _, name := range names(t, dest) {
				if name != tc.wrote {
					left = append(left, name)
				}
			}
			require.Len(t, left, 2, "the case probe's file and the normalization probe's are left, as the ACL keeps them")
			got := warn.String()
			for _, name := range left {
				assert.Contains(t, got, "Couldn't remove "+strconv.Quote(filepath.Join(dest, name)), "%s is named", name)
			}
			assert.Contains(t, got, "check whether the destination ignores case")
			assert.Contains(t, got, "check whether the destination ignores Unicode normalization")
			assert.Equal(t, 2, strings.Count(got, "(permission denied): delete it by hand"), got)
		})
	}
}
