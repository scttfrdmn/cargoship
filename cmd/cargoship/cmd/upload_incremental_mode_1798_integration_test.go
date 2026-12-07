//go:build integration

package cmd

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// encryptManifestModeNoticeText is part of the line a writer prints when
// --encrypt-manifest packs an incremental of a direct dataset into chunks
// (#1798 review round 2).
const encryptManifestModeNoticeText = "--encrypt-manifest packs every file into chunks, since an object per file " +
	"would be named by its path, but this dataset's versions store each file as its own object"

// uploadLoud is e.upload without --quiet, so what upload says of its transfer
// mode is in what it returns.
func (e *uploadEmulator) uploadLoud(t *testing.T, src, prefix string, args ...string) (string, error) {
	t.Helper()
	var out bytes.Buffer
	c := NewUploadCmd()
	c.SetArgs(append([]string{src, "s3://" + e.bucket + "/" + prefix,
		"--region", testRegion, "--ignore-budget"}, args...))
	c.SetOut(&out)
	c.SetErr(&out)
	c.SilenceUsage = true
	err := c.Execute()
	return out.String(), err
}

// TestUpload_IncrementalKeepsItsDatasetsMode pins the #1798 review round 2's
// I1 and N1 for `upload --incremental`. Sync's and ghostship run's
// incrementals kept their dataset's transfer mode (round 1), but upload's
// chose afresh from the tree. So `--shard-count` on an incremental of a
// direct dataset, or a tree grown past a direct-mode threshold, made a
// chunked version 2 of a direct dataset, and `dataset prune` then refused to
// compact the chain. --encrypt-manifest must still pack into chunks (#1037),
// so it says so.
func TestUpload_IncrementalKeepsItsDatasetsMode(t *testing.T) {
	e := newUploadEmulator(t)
	tree := func(t *testing.T) string {
		t.Helper()
		return writeSourceTree(t, map[string]string{
			"a.txt": "cargoship-test 1798 keep mode a\n", "b.txt": "cargoship-test 1798 keep mode b\n",
		})
	}
	change := func(t *testing.T, src string) {
		t.Helper()
		require.NoError(t, os.WriteFile(filepath.Join(src, "a.txt"), []byte("cargoship-test 1798 keep mode a, changed\n"), 0o600))
	}
	// v2 uploads an incremental of v1 under prefix with args; it returns both
	// versions, v1 first, and what v2's upload printed.
	v2 := func(t *testing.T, src, prefix string, args ...string) (v1m, v2m *manifest.Manifest, out string) {
		t.Helper()
		ms := e.versionsUnder(t, prefix, 1)
		out, err := e.uploadLoud(t, src, prefix, append([]string{"--incremental", "--prev-manifest",
			e.prevManifestFile(t, prefix, ms[0].UploadID)}, args...)...)
		require.NoError(t, err, out)
		vs := e.versionsUnder(t, prefix, 2)
		require.Equal(t, 2, vs[1].VersionOrdinal, "v2 joins v1's dataset")
		require.Equal(t, manifest.SyncTypeIncremental, vs[1].SyncType)
		return vs[0], vs[1], out
	}
	pruneDry := func(t *testing.T, prefix string, m *manifest.Manifest) (string, error) {
		t.Helper()
		return runOut(t, NewDatasetCmd(), "prune", "s3://"+e.bucket+"/"+prefix,
			"--dataset-id", m.DatasetID, "--keep-last", "1", "--dry-run", "--region", testRegion)
	}

	t.Run("a chunk flag on a direct dataset", func(t *testing.T) {
		const prefix = "keepmode-upload-flag"
		src := tree(t)
		_, err := e.upload(t, src, prefix)
		require.NoError(t, err)
		change(t, src)
		first, second, out := v2(t, src, prefix, "--shard-count", "4")
		require.Zero(t, first.TotalChunks, "v1 must go direct")
		assert.Zero(t, second.TotalChunks, "the incremental must keep its dataset's direct mode:\n%s", out)
		assert.Contains(t, out, "--shard-count shapes "+chunkFlagDeferred)
		assert.Contains(t, out, "--shard-count applies from the next full version (sync --force of this directory to this "+
			"destination; an upload without --incremental starts a dataset of its own)")
		assert.NotContains(t, out, chunkFlagNotice)

		pout, err := pruneDry(t, prefix, second)
		require.NoError(t, err, "a chain of one mode compacts:\n%s", pout)
		assert.NotContains(t, pout, "mixes direct-upload and chunked versions")
	})

	// #1844 (mutant R3): a version of deletions only stores neither direct
	// objects nor chunks, so the mode an incremental of it keeps is that of
	// its chain merged. Read from that version alone, the upload chose from
	// the tree, --shard-count made v3 chunked, and prune refused the chain.
	t.Run("a chunk flag on a direct dataset whose last version only deletes", func(t *testing.T) {
		const prefix = "keepmode-upload-deletes"
		src := writeSourceTree(t, map[string]string{
			"a.txt": "cargoship-test 1844 keep mode a\n", "b.txt": "cargoship-test 1844 keep mode b\n",
			"c.txt": "cargoship-test 1844 keep mode c\n",
		})
		require.NoError(t, e.sync(t, src, prefix, "--track-deletes"))
		require.NoError(t, os.Remove(filepath.Join(src, "c.txt")))
		require.NoError(t, e.sync(t, src, prefix, "--track-deletes"))
		vs := e.versionsUnder(t, prefix, 2)
		require.Zero(t, vs[0].TotalChunks, "v1 must go direct")
		require.True(t, vs[0].IsDirectUpload(), "v1 must go direct")
		require.Empty(t, vs[1].Files, "the test needs a v2 of deletions only")
		require.Empty(t, vs[1].Chunks, "the test needs a v2 of deletions only")
		require.Len(t, vs[1].DeletedPaths, 1, "the test needs a v2 of deletions only")
		require.Equal(t, "c.txt", filepath.Base(vs[1].DeletedPaths[0]), "the test needs a v2 of deletions only")

		change(t, src)
		out, err := e.uploadLoud(t, src, prefix, "--incremental", "--prev-manifest",
			e.prevManifestFile(t, prefix, vs[1].UploadID), "--shard-count", "4")
		require.NoError(t, err, out)
		vs = e.versionsUnder(t, prefix, 3)
		require.Equal(t, 3, vs[2].VersionOrdinal, "v3 joins the dataset")
		assert.Zero(t, vs[2].TotalChunks, "the incremental must keep its chain's direct mode:\n%s", out)
		assert.Contains(t, out, "--shard-count applies from the next full version (sync --force of this directory to this "+
			"destination; an upload without --incremental starts a dataset of its own)")

		pout, err := pruneDry(t, prefix, vs[2])
		require.NoError(t, err, "a chain of one mode compacts:\n%s", pout)
		assert.NotContains(t, pout, "mixes direct-upload and chunked versions")
	})

	t.Run("the tree crosses a direct-mode threshold", func(t *testing.T) {
		const prefix = "keepmode-upload-grown"
		src := tree(t)
		_, err := e.upload(t, src, prefix)
		require.NoError(t, err)
		// 16 MiB with two small files: a 5 MB average or more, so the tree
		// alone would be packed into chunks.
		require.NoError(t, os.WriteFile(filepath.Join(src, "big.bin"), bytes.Repeat([]byte("cargoship-test 1798 "), 16<<20/19+1), 0o600))
		first, second, out := v2(t, src, prefix)
		require.Zero(t, first.TotalChunks, "v1 must go direct")
		assert.Zero(t, second.TotalChunks, "the incremental must keep its dataset's direct mode:\n%s", out)
		require.Len(t, second.Files, 1, "v2 records the new file")
	})

	t.Run("a chunked dataset with no chunk flag", func(t *testing.T) {
		const prefix = "keepmode-upload-chunked"
		src := tree(t)
		_, err := e.upload(t, src, prefix, "--shard-count", "4")
		require.NoError(t, err)
		change(t, src)
		first, second, out := v2(t, src, prefix)
		require.Positive(t, first.TotalChunks, "v1 must pack into chunks")
		assert.Positive(t, second.TotalChunks, "the incremental must keep its dataset's chunked mode:\n%s", out)
	})

	t.Run("--encrypt-manifest on a direct dataset", func(t *testing.T) {
		const prefix = "keepmode-upload-encrypt"
		key := e.newKey(t)
		src := tree(t)
		_, err := e.upload(t, src, prefix)
		require.NoError(t, err)
		ms := e.versionsUnder(t, prefix, 1)
		require.Zero(t, ms[0].TotalChunks, "v1 must go direct")
		change(t, src)
		out, err := e.uploadLoud(t, src, prefix, "--incremental", "--prev-manifest", e.prevManifestFile(t, prefix, ms[0].UploadID),
			"--kms-key-id", key, "--encrypt-manifest")
		require.NoError(t, err, out)
		v2ID := e.newUploadID(t, prefix, ms[0].UploadID)
		var chunks int
		for _, k := range e.keysUnder(t, prefix, v2ID) {
			if strings.Contains(k, "/shard-") {
				chunks++
			}
		}
		assert.Positive(t, chunks, "--encrypt-manifest packs into chunks (#1037)")
		assert.Contains(t, out, encryptManifestModeNoticeText, "and says the dataset now mixes the two")
		assert.Contains(t, out, encryptManifestModeNotice())
		assert.Contains(t, out, "from this version on this dataset can't be pruned")
		assert.NotContains(t, out, "Upload a full version", "no full version makes it prunable")

		// #1845 review, I1: what the notice says. It said to write a full
		// version, but prune refuses a dataset with an encrypted-manifest
		// version whatever it keeps, so none helps.
		pruneRefusesEncrypted1845(t, e, prefix, ms[0].DatasetID, "2")
		require.NoError(t, e.sync(t, src, prefix, "--force", "--kms-key-id", key, "--encrypt-manifest"))
		pruneRefusesEncrypted1845(t, e, prefix, ms[0].DatasetID, "1")
	})
}

// pruneRefusesEncrypted1845 asserts that `dataset prune --keep-last keep` of
// dataset under prefix is refused for its encrypted-manifest version, as
// encryptManifestModeNotice says (#1845 review).
func pruneRefusesEncrypted1845(t *testing.T, e *uploadEmulator, prefix, dataset, keep string) {
	t.Helper()
	out, err := runOut(t, NewDatasetCmd(), "prune", "s3://"+e.bucket+"/"+prefix,
		"--dataset-id", dataset, "--keep-last", keep, "--dry-run", "--region", testRegion)
	require.Error(t, err, "--keep-last %s:\n%s", keep, out)
	assert.ErrorContains(t, err, "prune does not yet support encrypted-manifest datasets", "--keep-last %s", keep)
}

// TestCreateUpload_ResumeDirectWithChunkFlags pins the #1798 review round
// 2's N2: `create upload --resume` with --shards or --chunk-size-mb said it
// packed every file into chunks, though a resume keeps the transfer mode the
// upload started in (#1282), and a direct one resumed direct. It's a usage
// error, as it is for upload (#1461), and nothing is uploaded.
func TestCreateUpload_ResumeDirectWithChunkFlags(t *testing.T) {
	e := newUploadEmulator(t)
	src := smallTree(t)
	for i, args := range [][]string{{"--shards", "4"}, {"--chunk-size-mb", "5"}} {
		t.Run(args[0], func(t *testing.T) {
			prefix := "create-resume-chunkflag-" + string(rune('a'+i))
			id := "20261207-createcf" + string(rune('a'+i))
			e.saveInterruptedState(t, src, prefix, id, resume.TransferModeDirect)
			out, err := e.createUpload(t, append([]string{src, "--prefix", prefix, "--resume", "--upload-id", id}, args...)...)
			require.Error(t, err, out)
			assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
			assert.Contains(t, err.Error(), args[0]+" shapes chunks")
			assert.Contains(t, err.Error(), "stores each file as its own object")
			assert.NotContains(t, out, chunkFlagNotice)
			assert.Empty(t, e.keys(t, prefix))
		})
	}
}
