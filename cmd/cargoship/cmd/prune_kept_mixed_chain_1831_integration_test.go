//go:build integration

package cmd

import (
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestPrune_AKeptMixedChainThatIsntCompactedRestores pins #1831 (#1819
// items 1 and 2). v1 is a direct full version, v2 a chunked incremental of
// it, v3 a chunked full version and v4 a direct incremental of v3. Asked for
// --keep-last 3, the prune must compact v2 with v1, of another mode, and is
// refused; the refusal named --keep-last 4, which keeps v1 and so prunes
// nothing. It now names --keep-last 2, whose kept range, v4 on v3, compacts
// nothing though it mixes modes. That prune deletes v1 and v2 whole, and v4
// still restores through v3.
func TestPrune_AKeptMixedChainThatIsntCompactedRestores(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "prune-kept-mixed-1831"
	want := map[string]string{"a.txt": "cargoship-test 1831 a v1\n", "b.txt": "cargoship-test 1831 b v1\n"}
	src := writeSourceTree(t, want)
	change := func(name, body string) {
		want[name] = body
		touchFile(t, src, name, body, time.Now().Add(time.Duration(len(want))*time.Minute))
	}
	latest := func(n int) string {
		vs := deletionTestVersions(t, e, prefix)
		require.Len(t, vs, n)
		return vs[n-1].UploadID
	}

	out, err := e.upload(t, src, prefix, "--force-direct-upload")
	require.NoError(t, err, out)
	v1 := latest(1)
	change("a.txt", "cargoship-test 1831 a v2\n")
	out, err = e.upload(t, src, prefix, "--direct-upload=false", "--incremental", "--prev-manifest", e.prevManifestFile(t, prefix, v1))
	require.NoError(t, err, out)
	latest(2)
	change("b.txt", "cargoship-test 1831 b v3\n")
	require.NoError(t, e.sync(t, src, prefix, "--force", "--shard-count", "2"))
	v3 := latest(3)
	change("a.txt", "cargoship-test 1831 a v4\n")
	out, err = e.upload(t, src, prefix, "--force-direct-upload", "--incremental", "--prev-manifest", e.prevManifestFile(t, prefix, v3))
	require.NoError(t, err, out)
	latest(4)

	vs := deletionTestVersions(t, e, prefix)
	require.Empty(t, vs[0].Chunks, "the test needs a direct v1")
	require.NotEmpty(t, vs[1].Chunks, "and a chunked v2 on it")
	require.Equal(t, v1, vs[1].PreviousManifestID)
	require.NotEmpty(t, vs[2].Chunks, "and a chunked full v3")
	require.Empty(t, vs[2].PreviousManifestID)
	require.Empty(t, vs[3].Chunks, "and a direct v4 on it")
	require.Equal(t, v3, vs[3].PreviousManifestID)
	for _, v := range vs[1:] {
		require.Equal(t, vs[0].DatasetID, v.DatasetID, "one dataset")
	}

	base := "s3://" + e.bucket + "/" + prefix
	prune := func(keep string) (string, error) {
		return runOut(t, NewDatasetCmd(), "prune", base, "--dataset-id", vs[0].DatasetID, "--keep-last", keep,
			"--force", "--region", testRegion)
	}
	out, err = prune("3")
	require.Error(t, err, "v2 would be compacted with v1, of another mode:\n%s", out)
	assert.ErrorContains(t, err, "--keep-last 2 keeps fewer versions")
	assert.NotContains(t, err.Error(), "--keep-last 4", "it keeps every version, so it prunes nothing")

	out, err = prune("2")
	require.NoError(t, err, "the --keep-last the refusal names:\n%s", out)
	after := deletionTestVersions(t, e, prefix)
	require.Len(t, after, 2)
	assert.Equal(t, []string{vs[2].UploadID, vs[3].UploadID}, []string{after[0].UploadID, after[1].UploadID})
	assert.Empty(t, e.keysUnder(t, prefix, v1))
	assert.Empty(t, e.keysUnder(t, prefix, vs[1].UploadID))

	dir := t.TempDir()
	out, err = runOut(t, NewRestoreCmd(), base+"/uploads/"+vs[3].UploadID, dir, "--region", testRegion, "--all")
	require.NoError(t, err, out)
	for name, body := range want {
		got, err := os.ReadFile(findRestored(t, dir, name))
		require.NoError(t, err)
		assert.Equal(t, body, string(got), name)
	}
}
