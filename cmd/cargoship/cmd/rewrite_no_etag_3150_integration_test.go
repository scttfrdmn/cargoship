//go:build integration

package cmd

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// noETag3150 is what each refusal of #3150 says of the read.
const noETag3150 = "the store gave no ETag for"

// TestRewrites_RefusedWhenTheReadGaveNoETag pins #3150. A manifest read with
// no ETag left a rewrite of it nothing to be on condition of, so the rewrite
// was a plain write, of which balance, prune and upload --dvc-auto warned
// (#1852), and went on: of two writers that read the manifest, the one that
// stored second stored its manifest over the other's, as #3138 found of a
// store that refuses the condition. Now each such rewrite is refused, exit 1,
// before anything is written, and the error names the missing ETag. A dry
// run says the same. A proxy drops the ETag from each GET and HEAD of a
// manifest.
func TestRewrites_RefusedWhenTheReadGaveNoETag(t *testing.T) {
	t.Run("balance --execute", func(t *testing.T) {
		e := newUploadEmulator(t)
		prefix, id := balanceUpload(t, e, "no-etag-balance", 2, 16*1024, 4, "STANDARD")
		before, keys := e.manifestBody(t, prefix, id), e.keys(t, prefix)
		etagStrippingProxy(t)

		out, err := e.balance(t, prefix, id, nil, "--dry-run")
		require.Error(t, err, out)
		assert.Equal(t, 1, ExitCode(err))
		assert.Contains(t, out, "This balance --execute would be REFUSED")
		assert.Contains(t, out, noETag3150)

		out, err = e.balance(t, prefix, id, nil, "--execute", "--yes")
		require.Error(t, err, out)
		assert.Equal(t, 1, ExitCode(err))
		assert.Contains(t, err.Error(), "refusing to balance "+id+", so nothing was changed")
		assert.Contains(t, err.Error(), noETag3150)
		assert.Equal(t, before, e.manifestBody(t, prefix, id), "the manifest is as it was")
		assert.Equal(t, keys, e.keys(t, prefix), "nothing was written")
	})
	t.Run("balance --repair --execute", func(t *testing.T) {
		e := newUploadEmulator(t)
		const prefix = "no-etag-repair"
		_, kept, _ := misbalancedVersion(t, e, prefix, false, func() (map[string]string, []string, string) {
			return compactionRaceChain(t, e, prefix, 2, "--no-file-checksums")
		})
		url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + kept
		before := e.manifestBody(t, prefix, kept)
		etagStrippingProxy(t)

		out, err := runOut(t, NewBalanceCmd(), url, "--repair", "--region", testRegion)
		require.Error(t, err, out)
		assert.Equal(t, 1, ExitCode(err))
		assert.Contains(t, out, "This balance --repair --execute would be REFUSED")
		assert.Contains(t, out, noETag3150)

		out, err = runOut(t, NewBalanceCmd(), url, "--repair", "--execute", "--region", testRegion)
		require.Error(t, err, out)
		assert.Equal(t, 1, ExitCode(err))
		assert.Contains(t, err.Error(), "refusing to balance "+kept+", so nothing was changed")
		assert.Contains(t, err.Error(), noETag3150)
		assert.Equal(t, before, e.manifestBody(t, prefix, kept), "the repair isn't stored")
	})
	t.Run("dataset prune, compacting", func(t *testing.T) {
		e := newUploadEmulator(t)
		const prefix = "no-etag-prune"
		want, kept, _, dataset := compactionRaceDataset(t, e, prefix, 1)
		before, keys := e.manifestBody(t, prefix, kept), e.keys(t, prefix)
		etagStrippingProxy(t)
		for _, args := range [][]string{{"--dry-run"}, nil} {
			stdout, stderr, err := e.pruneSplit(t, prefix, dataset, 1, args...)
			require.Error(t, err, "%v\n%s\n%s", args, stdout, stderr)
			assert.Equal(t, 1, ExitCode(err), args)
			assert.Contains(t, err.Error(), "refusing to prune dataset "+dataset+", so nothing was changed: "+
				"compacting upload "+kept+" is refused, so nothing of it is stored", args)
			assert.Contains(t, err.Error(), noETag3150, args)
		}
		assert.Equal(t, before, e.manifestBody(t, prefix, kept), "the version isn't compacted")
		assert.Equal(t, keys, e.keys(t, prefix), "nothing was written or deleted")
		restoresAll(t, "s3://"+e.bucket+"/"+prefix+"/uploads/"+kept, want)
	})
	t.Run("dataset prune, stamping", func(t *testing.T) {
		e := newUploadEmulator(t)
		const prefix = "no-etag-stamp"
		ids, dataset := e.asOfFullChain3005(t, prefix)
		v4 := ids[3]
		before, keys := e.manifestBody(t, prefix, v4), e.keys(t, prefix)
		etagStrippingProxy(t)
		for _, args := range [][]string{{"--dry-run"}, nil} {
			stdout, stderr, err := e.pruneSplit(t, prefix, dataset, 2, args...)
			require.Error(t, err, "%v\n%s\n%s", args, stdout, stderr)
			assert.Equal(t, 1, ExitCode(err), args)
			assert.Contains(t, err.Error(), noETag3150+" its manifest s3://"+e.bucket+"/"+
				manifest.UploadKey(prefix, v4, manifest.ManifestFileNameGZ)+" when prune read it", args)
		}
		assert.Equal(t, before, e.manifestBody(t, prefix, v4), "the version isn't stamped")
		assert.Equal(t, keys, e.keys(t, prefix), "nothing was written or deleted")
	})
	t.Run("upload --dvc-auto", func(t *testing.T) {
		e := newUploadEmulator(t)
		const prefix = "no-etag-dvc"
		want := map[string]string{"dvc.yaml": "stages:\n  prepare:\n    cmd: echo prepare\n    outs:\n      - data\n",
			"data/f0.dat": "cargoship-test 3150 dvc no etag\n"}
		src := writeSourceTree(t, want)
		etagStrippingProxy(t)
		out, err := e.upload(t, src, prefix, "--direct-upload=false", "--dvc-auto")
		require.Error(t, err, out)
		assert.Equal(t, 1, ExitCode(err))
		assert.Contains(t, out, "DVC annotation manifest re-upload failed")
		assert.Contains(t, out, noETag3150)
		vs := deletionTestVersions(t, e, prefix)
		require.Len(t, vs, 1, "the upload is kept")
		for _, f := range vs[0].Files {
			assert.Nil(t, f.DVCMetadata, "%s: the manifest is the one the upload stored", f.Path)
		}
	})
}
