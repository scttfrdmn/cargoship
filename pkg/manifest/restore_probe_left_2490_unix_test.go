//go:build darwin || linux

package manifest

import (
	"bytes"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestProbes_NameWhatTheyCouldntRemove pins #2490: a restore's probes of
// whether its destination ignores case and Unicode normalization each
// create a file there and remove it. In a directory that lets a file be
// made in it and none be removed, as under an ACL on macOS or with the
// append-only attribute on Linux (noRemoval2490), the remove failed, and
// the files were left there without a word. Each one left is now named,
// on the warnings, with why, whether BatchRestore, RestoreRefusal or a DVC
// export probed. The restore's file goes under data/, whose removal isn't
// denied, so the restore itself succeeds.
//
// The #2523 review, F1: so is a directory RestoreRefusal made to check the
// destination, and couldn't remove, where it doesn't refuse the restore.
// The restore makes it too, but `restore jobs check`, and a Glacier restore
// without --wait, ask RestoreRefusal and don't restore.
func TestProbes_NameWhatTheyCouldntRemove(t *testing.T) {
	const key = "uploads/u/shard-0/chunk-0.tar.zst"
	m := &Manifest{Version: ManifestVersion, Bucket: "b", CompressionType: "zstd", SourcePath: "/src",
		Chunks: []ChunkEntry{{ID: 0, S3Key: key}},
		Files:  []FileEntry{{Path: "/src/data/a.txt", Size: 64, ChunkID: 0, S3Key: key, ObjectETag: "e", Mode: new(uint32(0o644))}}}
	targets := []string{"/src/data/a.txt"}
	const (
		caseProbe = "created to check whether the destination ignores case"
		normProbe = "created to check whether the destination ignores Unicode normalization"
		dirCheck  = "a directory made to check the restore's destination"
	)
	refusal := func(t *testing.T, dest string, warn *bytes.Buffer) {
		se := NewSelectiveExtractor(m, &mockS3Client{}, 0)
		se.warn = warn
		require.NoError(t, se.RestoreRefusal(t.Context(), targets, dest))
	}

	for _, tc := range []struct {
		name  string
		row   string // the directory noRemoval2490 makes for it
		sub   string // the destination, under that directory; "" for it
		probe func(t *testing.T, dest string, warn *bytes.Buffer)
		wrote string   // what the call itself writes there, if anything
		left  []string // what each entry left there was made for
	}{
		{"BatchRestore", "batch", "", func(t *testing.T, dest string, warn *bytes.Buffer) {
			client := &mockS3Client{chunks: map[string][]byte{key: buildZstdTar(t, m.Files)}}
			se := NewSelectiveExtractor(m, client, 0)
			se.warn = warn
			stats, err := se.BatchRestore(restoreCtx(t), targets, dest)
			require.NoError(t, err)
			assert.Equal(t, int64(1), stats.Restored, "errors: %v", stats.Errors)
		}, "data", []string{caseProbe, normProbe}},
		// data/, which its check of the writes made, is left too.
		{"RestoreRefusal", "refusal", "", refusal, "", []string{caseProbe, normProbe, dirCheck}},
		// The destination, which makeDestDirs made, is left: its probes'
		// files, and data/, are removed from it.
		{"RestoreRefusal, to a destination it makes there", "refusal-new", "out", refusal, "", []string{dirCheck}},
		{"a DVC export", "dvc", "", func(t *testing.T, dest string, warn *bytes.Buffer) {
			// Two sidecars that a volume that ignores case takes as one, so
			// the export probes.
			_, _ = sharedSidecarManifest("/src/d/Data.csv", "/src/d/data.csv").GenerateDVCFiles(dest,
				&DVCGenerateOptions{warn: warn})
		}, "d", []string{caseProbe, normProbe}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, reason := noRemoval2490(t, tc.row)
			// What the directory held already isn't counted. A directory
			// CARGOSHIP_APPEND_ONLY_DIR names is single-use all the same: a
			// second pass finds what the first left, and fails (the #2523
			// review, round 2, N2).
			before := names(t, dir)
			var warn bytes.Buffer
			tc.probe(t, filepath.Join(dir, tc.sub), &warn)

			var left []string
			for _, name := range names(t, dir) {
				if name != tc.wrote && !slices.Contains(before, name) {
					left = append(left, name)
				}
			}
			require.Len(t, left, len(tc.left), "what was made to check is left, as the directory keeps it: %s", warn.String())
			got := warn.String()
			for _, name := range left {
				assert.Contains(t, got, "Couldn't remove "+strconv.Quote(filepath.Join(dir, name))+", ", "%s is named", name)
			}
			for _, what := range tc.left {
				assert.Contains(t, got, what)
			}
			assert.Equal(t, len(tc.left), strings.Count(got, "("+reason+"): "), got)
			assert.Equal(t, len(tc.left), strings.Count(got, "\n"), "a line for each: %s", got)
		})
	}
}
