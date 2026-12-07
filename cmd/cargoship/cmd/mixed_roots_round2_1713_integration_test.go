//go:build integration

package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
)

// TestReaders_ARelativeOrUncleanRootIsOneRoot pins #1735's review, item 1.
// A ghostship cycle before #1782 recorded its source path as it was given: `ghostship run
// ./my-data`, which docs/start/keep-it-current.md shows, records "./my-data",
// with files "my-data/a.txt", as the scanner walks it; "." records "." with
// files "a.txt"; and an unclean absolute path, "/srv/./data", has files under
// "/srv/data". The check for a compacted chain of two roots compared those
// paths as written, so it counted every file outside the root, and restore
// --all refused a legitimate one-root upload, saying its versions were
// merged from different directories. Released versions wrote such
// manifests. Paths are now compared clean, and a "." root holds every
// relative path that doesn't leave it.
func TestReaders_ARelativeOrUncleanRootIsOneRoot(t *testing.T) {
	for _, tc := range []struct {
		name string
		cwd  func(dir, src string) string // the working directory the cycle runs in; "" leaves it
		root func(dir, src string) string // the source path the cycle is given
	}{
		{"a relative root", func(dir, _ string) string { return dir }, func(string, string) string { return "./src" }},
		{"the working directory", func(_, src string) string { return src }, func(string, string) string { return "." }},
		{"an unclean root", func(string, string) string { return "" }, func(dir, _ string) string { return dir + "/./src" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			ctx := context.Background()
			dir := t.TempDir()
			src := filepath.Join(dir, "src")
			want := map[string]string{"a.txt": "cargoship-test 1735 a\n", "b.txt": "cargoship-test 1735 b\n"}
			require.NoError(t, os.MkdirAll(filepath.Join(src, "sub"), 0o750))
			require.NoError(t, os.WriteFile(filepath.Join(src, "a.txt"), []byte(want["a.txt"]), 0o600))
			require.NoError(t, os.WriteFile(filepath.Join(src, "sub", "b.txt"), []byte(want["b.txt"]), 0o600))
			p := fleetCycleParams(t, e, src, e.s3)
			if cwd := tc.cwd(dir, src); cwd != "" {
				t.Chdir(cwd)
			}
			p.sourcePath = tc.root(dir, src)

			res, err := runOneSync(ctx, p)
			require.NoError(t, err)
			id := res.Result.UploadID
			m, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, p.prefix, id)
			require.NoError(t, err)
			// #1782: a cycle records its root cleaned now. The released
			// versions recorded it as given, and their manifests are what
			// this reads.
			m.SourcePath = filepath.ToSlash(p.sourcePath)
			require.NoError(t, m.UploadToS3(ctx, e.s3, true))
			require.Len(t, m.Files, 2)
			t.Logf("SourcePath=%q, files %q and %q", m.SourcePath, m.Files[0].Path, m.Files[1].Path)

			url := "s3://" + e.bucket + "/" + p.prefix + "/uploads/" + id
			dest := t.TempDir()
			out, err := runOut(t, NewRestoreCmd(), url, dest, "--all", "--region", testRegion)
			require.NoError(t, err, "restore refused a one-root upload:\n%s", out)
			assert.NotContains(t, out, "aren't under the source root")
			got := map[string]string{}
			require.NoError(t, filepath.WalkDir(dest, func(path string, d fs.DirEntry, err error) error {
				if err != nil || d.IsDir() {
					return err
				}
				body, err := os.ReadFile(path)
				got[filepath.Base(path)] = string(body)
				return err
			}))
			assert.Equal(t, want, got, "both files are restored")

			out, err = runOut(t, NewVerifyCmd(), url, "--region", testRegion)
			require.NoError(t, err, out)
			assert.NotContains(t, out, "aren't under the source root")
		})
	}
}

// TestReaders_NewerVersionsOnACompactedChainOfTwoRootsAreLoud pins #1735's
// review, item 2. A compacted chain of two roots with a newer version on
// top, from the newer root, is a chain whose versions record one root, so
// only the merged dataset shows the files outside it: restore and verify
// must check the dataset the chain merges to, not the version they were
// given, which holds only its own change.
func TestReaders_NewerVersionsOnACompactedChainOfTwoRootsAreLoud(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	const prefix = "mixed-compacted-on-1713"
	m1, m2 := e.mixedChain(t, prefix, false)
	compacted := manifest.MergeChain([]*manifest.Manifest{m2, m1})
	compacted.PreviousManifestID, compacted.SyncType = "", manifest.SyncTypeFull
	require.NoError(t, compacted.UploadToS3(ctx, e.s3, true))
	// v3, from v2's root, on the compacted v2.
	require.NoError(t, os.WriteFile(filepath.Join(m2.SourcePath, "y.txt"), []byte("cargoship-test 1713 y, v3\n"), 0o600))
	const v3 = "20261206-1713000000000003"
	e.incrementalUpload(t, m2.SourcePath, prefix, v3, func(cfg *pipeline.PipelineConfig) {
		cfg.SyncType, cfg.PreviousUploadID = manifest.SyncTypeIncremental, m2.UploadID
		cfg.IncludeOnlyFiles = []string{"y.txt"}
		cfg.DatasetID, cfg.VersionOrdinal = m1.DatasetID, 3
	})
	m3, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, v3)
	require.NoError(t, err)
	require.Equal(t, m2.UploadID, m3.PreviousManifestID)
	require.Equal(t, m2.SourcePath, m3.SourcePath, "v3's chain records one root")

	url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + v3
	dest := t.TempDir()
	out, err := runOut(t, NewRestoreCmd(), url, dest, "--all", "--region", testRegion)
	if assert.Error(t, err, "restore of a version on a compacted chain of two roots went ahead:\n%s", out) {
		t.Log(err)
		assert.ErrorContains(t, err, "--allow-mixed-roots")
		assert.ErrorContains(t, err, m1.SourcePath, "a file outside the root")
	}
	entries, err := os.ReadDir(dest)
	require.NoError(t, err)
	assert.Empty(t, entries, "a refused restore writes nothing")

	for name, c := range map[string]func() (string, error){
		"list":   func() (string, error) { return runOut(t, NewListCmd(), url, "--region", testRegion) },
		"verify": func() (string, error) { return runOut(t, NewVerifyCmd(), url, "--region", testRegion) },
	} {
		out, err := c()
		require.NoError(t, err, out)
		assert.Contains(t, out, "aren't under the source root", "%s says so:\n%s", name, out)
	}
}

// TestDVC_AChainOfTwoSourceRoots pins #1735's review, item 5. The dvc
// commands read the dataset as restore does and said nothing of a chain of
// two source roots, and `dvc export` wrote .dvc sidecars for the copy a
// newer version replaced. `dvc stages` and `dvc status` now warn, on stderr,
// so --json stays parseable; `dvc export` refuses, as download does, unless
// --allow-mixed-roots.
func TestDVC_AChainOfTwoSourceRoots(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "mixed-dvc-1713"
	m1, m2 := e.mixedChain(t, prefix, false)
	url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + m2.UploadID

	var stdout, stderr bytes.Buffer
	c := NewDVCCmd()
	c.SetArgs([]string{"stages", url, "--json", "--region", testRegion})
	c.SetOut(&stdout)
	c.SetErr(&stderr)
	c.SilenceUsage = true
	require.NoError(t, c.Execute(), stderr.String())
	var stages map[string]int
	assert.NoError(t, json.Unmarshal(stdout.Bytes(), &stages), "stdout is the JSON alone: %s", stdout.String())
	assert.Contains(t, stderr.String(), "source roots", "dvc stages warns")

	out, err := runOut(t, NewDVCCmd(), "status", m2.SourcePath, url, "--region", testRegion)
	require.NoError(t, err, out)
	assert.Contains(t, out, "source roots", "dvc status warns:\n%s", out)

	dvcOut := filepath.Join(t.TempDir(), "dvc")
	out, err = runOut(t, NewDVCCmd(), "export", url, dvcOut, "--region", testRegion)
	if assert.Error(t, err, "dvc export wrote .dvc files for a chain of two roots:\n%s", out) {
		t.Log(err)
		assert.ErrorContains(t, err, "--allow-mixed-roots")
		assert.ErrorContains(t, err, m2.SourcePath, "the root its version records")
		assert.ErrorContains(t, err, m1.SourcePath, "and a file outside it")
	}
	assert.NoDirExists(t, dvcOut, "a refused export writes nothing")

	out, err = runOut(t, NewDVCCmd(), "export", url, dvcOut, "--allow-mixed-roots", "--region", testRegion)
	require.NoError(t, err, out)
	assert.FileExists(t, filepath.Join(dvcOut, "y.txt.dvc"), "v2's y.txt, under v2's root")
}
