//go:build integration

package cmd

import (
	"context"
	"crypto/rand"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// rebalancedVersion stores two files of random bytes under prefix, chunked
// over 4 shards, saves the upload's manifest as a --prev-manifest file, and
// then runs `cargoship balance --execute` on it, which moves its one chunk to
// a new key, rewrites its manifest, and deletes the chunk at the old key
// (#903). It returns the source, what it holds, the upload, and the file,
// which names the chunk at its old key.
func rebalancedVersion(t *testing.T, e *uploadEmulator, prefix string) (src string, want map[string]string, id, prev string) {
	t.Helper()
	return rebalancedVersionWith(t, e, prefix, nil)
}

// rebalancedVersionWith is rebalancedVersion that runs beforeBalance, if not
// nil, on the upload just before the rebalance.
func rebalancedVersionWith(t *testing.T, e *uploadEmulator, prefix string, beforeBalance func(id string)) (src string,
	want map[string]string, id, prev string) {
	t.Helper()
	want = map[string]string{}
	for i := range 2 {
		buf := make([]byte, 16*1024)
		_, err := rand.Read(buf)
		require.NoError(t, err)
		want[fmt.Sprintf("f%03d.dat", i)] = string(buf)
	}
	src = writeSourceTree(t, want)
	_, err := e.upload(t, src, prefix, "--direct-upload=false", "--shard-count", "4")
	require.NoError(t, err)
	id = e.newUploadID(t, prefix)
	prev = e.prevManifestFile(t, prefix, id)
	saved, err := manifest.LoadManifestFromFile(prev)
	require.NoError(t, err)
	require.Len(t, saved.Chunks, 1, "2 files over 4 shards is one chunk, which the rebalance moves")
	if beforeBalance != nil {
		beforeBalance(id)
	}

	out, err := e.balance(t, prefix, id, nil, "--execute")
	require.NoError(t, err, out)
	keys := e.keys(t, prefix)
	require.NotEmpty(t, rebalanceChunks(keys), "the rebalance wrote its chunks:\n%s", out)
	for _, k := range manifest.OwnObjectKeys(saved, prefix) {
		require.NotContains(t, keys, k, "the rebalance deleted the chunk at its old key:\n%s", out)
	}
	return src, want, id, prev
}

// TestUpload_IncrementalOnARebalancedVersionBuildsOnIt pins #1761's review
// round 2, item 1: the check of #1746 that the version an `upload
// --incremental` builds on still holds its data objects judged the
// --prev-manifest file, a local copy, not the manifest the destination holds.
// `cargoship balance --execute` moves an upload's chunks and rewrites its
// stored manifest, so a copy saved before it names chunks that are gone. The
// upload refused a healthy version and said to finish its delete with
// `cargoship delete`, which would have removed it. The stored manifest is
// what's judged now, and the new version restores.
func TestUpload_IncrementalOnARebalancedVersionBuildsOnIt(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "incr-rebalanced-1761"
	src, want, v1, prev := rebalancedVersion(t, e, prefix)

	body := "cargoship-test 1761 f000, version two\n"
	touchFile(t, src, "f000.dat", body, time.Now().Add(-time.Hour))
	want["f000.dat"] = body
	out, err := e.upload(t, src, prefix, "--direct-upload=false", "--incremental", "--prev-manifest", prev)
	require.NoError(t, err, "a rebalanced version is not one a delete left without its data:\n%s", out)
	assert.NotContains(t, out, "cargoship delete", "nothing says to delete it")
	v2 := e.newUploadID(t, prefix, v1)
	m, err := manifest.DownloadFromS3(context.Background(), e.s3, e.bucket, prefix, v2)
	require.NoError(t, err)
	assert.Equal(t, v1, m.PreviousManifestID, "the new version builds on it")
	restoresAll(t, "s3://"+e.bucket+"/"+prefix+"/uploads/"+v2, want)
}

// TestUpload_IncrementalOnARebalancedVersionWithLostDataIsRefused: a
// rebalanced version whose data objects a delete then removed is still
// refused (#1746), and judged by the manifest the destination holds (#1761
// review round 2), so the refusal names a chunk at the key the rebalance
// moved it to.
func TestUpload_IncrementalOnARebalancedVersionWithLostDataIsRefused(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "incr-rebalanced-lost-1761"
	src, _, v1, prev := rebalancedVersion(t, e, prefix)
	t.Logf("dropped %v", dropUploadData(t, e, prefix, v1))

	touchFile(t, src, "f000.dat", "cargoship-test 1761 f000, version two\n", time.Now().Add(-time.Hour))
	out, err := e.upload(t, src, prefix, "--direct-upload=false", "--incremental", "--prev-manifest", prev)
	require.Error(t, err, "an upload must not build on a version whose data is gone:\n%s", out)
	t.Log(err)
	assert.Contains(t, err.Error(), "data objects its manifest names")
	assert.Contains(t, err.Error(), "/chunk-rebalance-", "it names a chunk the stored manifest names")
	assert.Contains(t, err.Error(), "cargoship delete s3://"+e.bucket+"/"+prefix+"/uploads/"+v1)
	assert.Equal(t, ExitError, ExitCode(err))
	assert.Equal(t, []string{v1}, uploadIDs(e.keys(t, prefix), prefix), "nothing is uploaded or recorded on it")
}
