//go:build integration

package cmd

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// notStored3175 is what a restore says of a file the manifest records no
// object for (#3163), after the file's path.
const notStored3175 = ": the manifest records no object for it (its s3_key is empty)"

// keyless3175 empties the s3_key of each file of m whose path ends in one of
// names, as PatchDuplicateLocations leaves a duplicate it found no original
// for, and returns m.
func keyless3175(m *manifest.Manifest, names ...string) *manifest.Manifest {
	for i := range m.Files {
		for _, name := range names {
			if strings.HasSuffix(m.Files[i].Path, "/"+name) {
				m.Files[i].S3Key = ""
			}
		}
	}
	return m
}

// TestRestore_AFileWithNoS3KeyIsDecidedFirst pins the #3175 review, round
// 1. A file the manifest records no object for is decided first, as not
// stored, by the pre-flight, a dry run and the restore alike, so a dry run
// and the restore name the same files failing, for that reason, and the
// restore restores the rest:
//
//   - Under --skip-existing, with the file at its path, the restore kept it
//     and exited 0, where the dry run said it would fail.
//   - Under the default policy, with the file at its path, the restore was
//     refused as a whole, as a file already there, where the dry run also
//     listed it as one file that would fail.
//   - --dvc-stage and --git-commit said "no files found" when each file
//     they select records no object, as they asked for the files' chunk
//     keys, which such a file has none of.
func TestRestore_AFileWithNoS3KeyIsDecidedFirst(t *testing.T) {
	e := newUploadEmulator(t)
	for _, tc := range []struct {
		name     string
		edit     func(m *manifest.Manifest)
		args     []string
		there    bool     // a.txt is already at the destination
		failed   []string // the files that fail as not stored
		restored []string
	}{
		{"skip existing, the file there", func(m *manifest.Manifest) { keyless3175(m, "a.txt") },
			[]string{"--file", "a.txt", "--file", "b.txt", "--skip-existing"}, true, []string{"a.txt"}, []string{"b.txt"}},
		{"the default policy, the file there", func(m *manifest.Manifest) { keyless3175(m, "a.txt") },
			[]string{"--file", "a.txt", "--file", "b.txt"}, true, []string{"a.txt"}, []string{"b.txt"}},
		{"a DVC stage", func(m *manifest.Manifest) {
			for i := range m.Files {
				if strings.HasSuffix(m.Files[i].Path, "/a.txt") {
					m.Files[i].DVCMetadata = &manifest.DVCMetadata{Stage: "train"}
				}
			}
			keyless3175(m, "a.txt")
		}, []string{"--dvc-stage", "train"}, false, []string{"a.txt"}, nil},
		{"a git commit", func(m *manifest.Manifest) {
			m.GitMetadata = &manifest.GitMetadata{Commit: "c0ffee3175"}
			keyless3175(m, "a.txt", "b.txt", "run.sh")
		}, []string{"--git-commit", "c0ffee3175"}, false, []string{"a.txt", "b.txt", "run.sh"}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prefix := "ns-3175-" + strings.ReplaceAll(tc.name, " ", "-")
			prefix = strings.ReplaceAll(prefix, ",", "")
			url := e.uploadedURL(t, prefix, "--direct-upload=false")
			m := e.manifestOf(t, prefix, url[strings.LastIndex(url, "/")+1:])
			tc.edit(m)
			e.storeManifest2777(t, m)

			out := filepath.Join(t.TempDir(), "out")
			there := filepath.Join(out, "a.txt")
			if tc.there {
				require.NoError(t, os.MkdirAll(out, 0o755))
				require.NoError(t, os.WriteFile(there, []byte("cargoship-test 3175: already there"), 0o644))
			}
			args := append([]string{"restore", url, out, "--region", testRegion}, tc.args...)

			dry, err := runRootAll(t, append(args, "--dry-run")...)
			require.NoError(t, err, "the dry run: %s", dry)
			real, rerr := runRootAll(t, args...)
			require.Error(t, rerr, "the restore fails the files with no object: %s", real)
			assert.Equal(t, 1, ExitCode(rerr), "%v", rerr)
			for _, what := range []struct{ run, said string }{{"the dry run", dry}, {"the restore", real + rerr.Error()}} {
				assert.NotContains(t, what.said, "no files found", what.run)
				assert.NotContains(t, what.said, "already exist", what.run)
				for _, name := range tc.failed {
					assert.Contains(t, what.said, name+notStored3175, "%s names %s: %s", what.run, name, what.said)
				}
			}
			assert.Contains(t, dry, "would fail")
			for _, name := range tc.restored {
				assert.NotEmpty(t, fileUnder(t, out, name), "%s is restored: %s", name, real)
			}
			if tc.there {
				got, err := os.ReadFile(there)
				require.NoError(t, err)
				assert.Equal(t, "cargoship-test 3175: already there", string(got), "what is at a.txt's path is untouched")
			}
		})
	}
}
