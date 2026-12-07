//go:build integration

package cmd

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestUpload_AnIncrementalThatMixesItsDataset pins the #1845 review's nit 2
// and I2. --direct-upload=false or --direct-upload-threshold-mb 0 on an
// incremental of a direct dataset, or --force-direct-upload on one of a
// chunked dataset, chooses the version's mode outright, so the dataset mixes
// the two, which prune can't compact; the threshold said nothing, and
// --direct-upload=false only that it packed. Each now says so, with the two
// ways to prune, and each way is followed here: a --keep-last that keeps the
// dataset's full version, and a full version to prune to. That is
// `sync --force` of the directory to the destination; the notice said
// "upload without --incremental", which starts a dataset of its own.
func TestUpload_AnIncrementalThatMixesItsDataset(t *testing.T) {
	e := newUploadEmulator(t)
	prune := func(t *testing.T, prefix, dataset, keep string) (string, error) {
		t.Helper()
		return runOut(t, NewDatasetCmd(), "prune", "s3://"+e.bucket+"/"+prefix,
			"--dataset-id", dataset, "--keep-last", keep, "--dry-run", "--region", testRegion)
	}
	// mixed uploads a v1 with v1Args and an incremental v2 with flag under
	// prefix, and returns the tree and both versions, with what v2 printed.
	mixed := func(t *testing.T, prefix string, v1Args []string, flag ...string) (src string, v1, v2 *manifest.Manifest, out string) {
		t.Helper()
		src = writeSourceTree(t, map[string]string{
			"a.txt": "cargoship-test 1844 mix a\n", "b.txt": "cargoship-test 1844 mix b\n",
		})
		_, err := e.upload(t, src, prefix, v1Args...)
		require.NoError(t, err)
		ms := e.versionsUnder(t, prefix, 1)
		require.NoError(t, os.WriteFile(filepath.Join(src, "a.txt"), []byte("cargoship-test 1844 mix a, v2\n"), 0o600))
		out, err = e.uploadLoud(t, src, prefix, append([]string{"--incremental", "--prev-manifest",
			e.prevManifestFile(t, prefix, ms[0].UploadID)}, flag...)...)
		require.NoError(t, err, out)
		vs := e.versionsUnder(t, prefix, 2)
		require.Equal(t, vs[0].DatasetID, vs[1].DatasetID, "v2 joins v1's dataset")
		return src, vs[0], vs[1], out
	}

	for i, tc := range []struct {
		name, flag string
		args       []string
		v1Args     []string
		parentMode string
	}{
		{"--direct-upload=false on a direct dataset", "--direct-upload=false", []string{"--direct-upload=false"},
			nil, resume.TransferModeDirect},
		{"--direct-upload-threshold-mb 0 on a direct dataset", "--direct-upload-threshold-mb 0",
			[]string{"--direct-upload-threshold-mb", "0"}, nil, resume.TransferModeDirect},
		{"--force-direct-upload on a chunked dataset", "--force-direct-upload", []string{"--force-direct-upload"},
			[]string{"--shard-count", "4"}, resume.TransferModeChunked},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prefix := "mix-1844-" + string(rune('a'+i))
			src, v1, v2, out := mixed(t, prefix, tc.v1Args, tc.args...)
			require.Equal(t, tc.parentMode == resume.TransferModeDirect, v1.IsDirectUpload(), "v1's mode")
			require.Equal(t, tc.parentMode == resume.TransferModeChunked, v2.IsDirectUpload(),
				"v2 is stored the other way:\n%s", out)
			assert.Contains(t, out, incrementalModeMixNotice(tc.flag, tc.parentMode, uploadFullVersionHow))
			assert.Contains(t, out, tc.flag+" ", "the notice names the flag")
			assert.Contains(t, out, "so from this version it mixes the two")
			assert.Contains(t, out, "or write a full version (sync --force of this directory to this destination; "+
				"an upload without --incremental starts a dataset of its own) and prune to it")

			pout, err := prune(t, prefix, v1.DatasetID, "1")
			require.Error(t, err, "v2's chain mixes:\n%s", pout)
			assert.ErrorContains(t, err, "the chain mixes direct-upload and chunked versions")
			// The notice's first way: a --keep-last that keeps the full version.
			pout, err = prune(t, prefix, v1.DatasetID, "2")
			require.NoError(t, err, "a kept range that starts at the full version compacts nothing:\n%s", pout)
			// Its second: a full version of the dataset, and a prune to it.
			require.NoError(t, e.sync(t, src, prefix, "--force"))
			vs := e.versionsUnder(t, prefix, 3)
			assert.Equal(t, v1.DatasetID, vs[2].DatasetID, "sync --force continues the upload's dataset")
			assert.Equal(t, 3, vs[2].VersionOrdinal)
			assert.Equal(t, manifest.SyncTypeFull, vs[2].SyncType)
			pout, err = prune(t, prefix, v1.DatasetID, "1")
			require.NoError(t, err, "a prune to the full version compacts nothing:\n%s", pout)
		})
	}

	t.Run("a plain upload starts a new dataset", func(t *testing.T) {
		const prefix = "mix-1844-plain"
		src, v1, v2, _ := mixed(t, prefix, nil, "--direct-upload=false")
		_, err := e.upload(t, src, prefix)
		require.NoError(t, err)
		id := e.newUploadID(t, prefix, v1.UploadID, v2.UploadID)
		var plain *manifest.Manifest
		for _, m := range e.versionsUnder(t, prefix, 3) {
			if m.UploadID == id {
				plain = m
			}
		}
		require.NotNil(t, plain)
		assert.NotEqual(t, v1.DatasetID, plain.DatasetID, "a plain upload is a dataset of its own")
		assert.Equal(t, 1, plain.VersionOrdinal)
		out, err := prune(t, prefix, v1.DatasetID, "1")
		require.Error(t, err, out)
		assert.ErrorContains(t, err, "the chain mixes direct-upload and chunked versions")
	})
}
