//go:build integration

package cmd

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
	"github.com/scttfrdmn/cargoship/pkg/tui"
)

// restoredFiles2728 is each regular file under dir, by its path below dir,
// with its content.
func restoredFiles2728(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	require.NoError(t, filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return err
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(dir, p)
		out[filepath.ToSlash(rel)] = string(data)
		return err
	}))
	return out
}

// TestCompaction_AnUnstoredEntryReadsAsTheChain pins #2728's review round
// 7. A version written before v0.42.0 may record a file with no S3Key, a
// failed run's entry (#902), which the merged view of a chain drops. Round
// 6's compaction kept such an entry, for the rule for a rename only in
// case, among its files, so every reader of the compaction alone read it
// as a file of the version: verify failed it as a file that names no stored
// object, where it passed the chain. The compaction keeps it apart now
// (UnstoredFiles), and each reader reads the compacted dataset as it reads
// the chain.
func TestCompaction_AnUnstoredEntryReadsAsTheChain(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	const prefix = "unstored-compacted-2728"
	src := filepath.Join(t.TempDir(), "data")
	require.NoError(t, os.MkdirAll(src, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(src, "a.txt"), []byte("cargoship-test 2728 a\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(src, "b.txt"), []byte("cargoship-test 2728 b, v1\n"), 0o600))
	out, err := e.upload(t, src, prefix, "--direct-upload=false")
	require.NoError(t, err, out)
	v1 := e.newUploadID(t, prefix)
	m1, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, v1)
	require.NoError(t, err)
	// v1 as a failed run before v0.42.0 recorded it: c.txt, never stored.
	c := m1.Files[0]
	c.Path, c.S3Key, c.Checksum = filepath.Join(filepath.Dir(c.Path), "c.txt"), "", ""
	m1.Files = append(m1.Files, c)
	m1.TotalFiles, m1.TotalBytes = m1.TotalFiles+1, m1.TotalBytes+c.Size
	require.NoError(t, m1.UploadToS3(ctx, e.s3, true))

	require.NoError(t, os.WriteFile(filepath.Join(src, "b.txt"), []byte("cargoship-test 2728 b, v2\n"), 0o600))
	const v2 = "20261222-2728000000000002"
	e.incrementalUpload(t, src, prefix, v2, func(cfg *pipeline.PipelineConfig) {
		cfg.SyncType, cfg.PreviousUploadID = manifest.SyncTypeIncremental, v1
		cfg.IncludeOnlyFiles = []string{"b.txt"}
		cfg.DatasetID, cfg.VersionOrdinal = m1.DatasetID, 2
		pipeline.DisableAutoDirectUpload(cfg)
	})

	url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + v2
	// read is what each reader makes of the dataset at url: whether it
	// passed, and the files it restored or was shown.
	type read struct {
		ok    bool
		files map[string]string
		shown []string
	}
	readAll := func(t *testing.T) map[string]read {
		t.Helper()
		got := map[string]read{}
		for name, args := range map[string][]string{
			"verify":        {url},
			"verify --deep": {url, "--deep"},
			"list":          {url},
			"info":          {url},
		} {
			cmd := NewVerifyCmd()
			switch name {
			case "list":
				cmd = NewListCmd()
			case "info":
				cmd = NewInfoCmd()
			}
			out, err := runOut(t, cmd, append(args, "--region", testRegion)...)
			assert.NoError(t, err, "%s:\n%s", name, out)
			assert.NotContains(t, out, "c.txt", "%s names the entry never stored:\n%s", name, out)
			got[name] = read{ok: err == nil}
		}
		dest := t.TempDir()
		out, err := runOut(t, NewRestoreCmd(), url, dest, "--all", "--region", testRegion)
		assert.NoError(t, err, "restore:\n%s", out)
		got["restore"] = read{ok: err == nil, files: restoredFiles2728(t, dest)}
		dest = t.TempDir()
		out, err = runOut(t, NewDownloadCmd(), url, dest, "--region", testRegion)
		assert.NoError(t, err, "download:\n%s", out)
		got["download"] = read{ok: err == nil, files: restoredFiles2728(t, dest)}
		var shown []string
		dest = t.TempDir()
		out, err = runOut(t, newBrowseCmd(func(m *manifest.Manifest, destHint string) (*tui.RestoreResult, error) {
			for _, f := range m.Files {
				shown = append(shown, filepath.Base(f.Path))
			}
			slices.Sort(shown)
			return selectAllFiles(m, destHint)
		}), url, dest, "--region", testRegion)
		assert.NoError(t, err, "browse:\n%s", out)
		got["browse"] = read{ok: err == nil, files: restoredFiles2728(t, dest), shown: shown}
		return got
	}

	chain := readAll(t)
	want := map[string]string{"a.txt": "cargoship-test 2728 a\n", "b.txt": "cargoship-test 2728 b, v2\n"}
	for _, name := range []string{"restore", "download", "browse"} {
		assert.Equal(t, want, chain[name].files, "%s of the chain", name)
	}
	assert.Equal(t, []string{"a.txt", "b.txt"}, chain["browse"].shown, "browse of the chain")

	out, err = runOut(t, NewDatasetCmd(), "prune", "s3://"+e.bucket+"/"+prefix, "--dataset-id", m1.DatasetID,
		"--keep-last", "1", "--force", "--region", testRegion)
	require.NoError(t, err, out)
	compacted, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, v2)
	require.NoError(t, err)
	require.Empty(t, compacted.PreviousManifestID, "v2 was compacted")
	require.NotNil(t, compacted.Compaction)
	if assert.Len(t, compacted.UnstoredFiles, 1, "the compaction keeps the record of c.txt (#2747)") {
		assert.Equal(t, "c.txt", filepath.Base(compacted.UnstoredFiles[0].Path))
	}
	assert.False(t, slices.ContainsFunc(compacted.Files, func(f manifest.FileEntry) bool { return f.S3Key == "" }),
		"apart from its files: %v", compacted.Files)

	assert.Equal(t, chain, readAll(t), "each reader reads the compacted dataset as it reads the chain")
}
