//go:build integration

package cmd

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// putMultipart2051 stores body at key as a one-part multipart upload, so its
// ETag isn't the body's MD5, as an SSE-KMS object's or a multipart write's
// isn't. Its size is the body's.
func (e *uploadEmulator) putMultipart2051(t *testing.T, key string, body []byte) {
	t.Helper()
	ctx := context.Background()
	cmu, err := e.s3.CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{Bucket: aws.String(e.bucket),
		Key: aws.String(key)})
	require.NoError(t, err)
	up, err := e.s3.UploadPart(ctx, &s3.UploadPartInput{Bucket: aws.String(e.bucket), Key: aws.String(key),
		UploadId: cmu.UploadId, PartNumber: aws.Int32(1), Body: bytes.NewReader(body)})
	require.NoError(t, err)
	_, err = e.s3.CompleteMultipartUpload(ctx, &s3.CompleteMultipartUploadInput{Bucket: aws.String(e.bucket),
		Key: aws.String(key), UploadId: cmu.UploadId, MultipartUpload: &types.CompletedMultipartUpload{
			Parts: []types.CompletedPart{{ETag: up.ETag, PartNumber: aws.Int32(1)}}}})
	require.NoError(t, err)
}

// keptCompaction2051 is a write-only writer with v1, v2 and v3, where v3
// replaced the file v2 did, so the dataset reads nothing of v2's. With
// balanced set, a `cargoship balance --execute` rewrote v3 and a cycle
// within the entry's age recorded it. A `dataset prune --keep-last 1` then
// compacted v3, and the objects of v1 and v2 it removed are stored again:
// the state a prune whose check after its store failed leaves, the
// compaction and its backup kept and nothing deleted (#2054 review). The
// dataset restores. key is v3's manifest key.
func keptCompaction2051(t *testing.T, e *uploadEmulator, balanced bool) (p syncRunParams, want map[string]string,
	v2, v3, key string) {
	t.Helper()
	ctx := context.Background()
	p, want, v1 := writeOnlyPackedWriter(t, e)
	src := p.sourcePath
	want["b.dat"] = randomText(t, 5<<20+1<<19)
	touchFile(t, src, "b.dat", want["b.dat"], time.Now().Add(-time.Hour))
	res, err := runOneSync(ctx, p)
	require.NoError(t, err)
	v2 = res.Result.UploadID
	want["b.dat"], want["c.dat"] = randomText(t, 5<<20+1<<19), randomText(t, 5<<20+1<<19)
	touchFile(t, src, "b.dat", want["b.dat"], time.Now().Add(-time.Hour))
	touchFile(t, src, "c.dat", want["c.dat"], time.Now().Add(-time.Hour))
	res, err = runOneSync(ctx, p)
	require.NoError(t, err)
	v3 = res.Result.UploadID
	if balanced {
		out, err := e.balance(t, p.prefix, v3, nil, "--execute")
		require.NoError(t, err, out)
		res, err = runOneSync(ctx, p)
		require.NoError(t, err)
		require.True(t, res.NoChanges)
		require.Equal(t, []string{v3}, rewritesOf(t, p), "a cycle within the entry's age recorded the balance")
	}
	saved := map[string][]byte{}
	for _, id := range []string{v1, v2} {
		for _, k := range e.keysUnder(t, p.prefix, id) {
			saved[k] = e.object(t, k)
		}
	}
	pruneWriter(t, e, p, 1)
	key = p.prefix + "/uploads/" + v3 + "/" + manifest.ManifestFileNameGZ
	require.Contains(t, e.keysUnder(t, p.prefix, v3), key+preCompactBackupSuffix, "the prune compacted v3")
	for k, b := range saved {
		e.putObject(t, k, string(b))
	}
	assertDatasetRestores(t, e, p.prefix, want)
	return p, want, v2, v3, key
}

// assertDeleteSeen2051 deletes v2 with `delete --allow-dependents`, then
// checks that the next cycle uploads a full version, which restores: the
// stored dataset chains through v2, and the manifest at v3's key, put back
// over the compaction with its backup kept, isn't the compaction, so it
// doesn't explain v2's absence.
func assertDeleteSeen2051(t *testing.T, e *uploadEmulator, p syncRunParams, want map[string]string, v2 string) {
	t.Helper()
	out, err := runOut(t, NewDeleteCmd(), "s3://"+e.bucket+"/"+p.prefix+"/uploads/"+v2, "--yes", "--allow-dependents",
		"--region", testRegion)
	require.NoError(t, err, out)
	require.Empty(t, e.keysUnder(t, p.prefix, v2))
	n := len(deletionTestVersions(t, e, p.prefix))
	res, err := runOneSync(context.Background(), p)
	require.NoError(t, err)
	t.Logf("warning: %s; note: %s; chain %v", heartbeatWarning(res), res.CacheNote, entryChain(t, p))
	assert.False(t, res.NoChanges, "the stored dataset chains through v2, which is deleted: a full version")
	assert.Equal(t, manifest.SyncTypeFull, res.SyncType)
	assert.Len(t, deletionTestVersions(t, e, p.prefix), n+1)
	assertDatasetRestores(t, e, p.prefix, want)
}

// TestRunOneSync_APutBackOverAMarkedCompactionBelowTheParentIsAFullVersion
// pins #2054's review, P1. A cycle in keptCompaction2051's state recorded
// v3's compaction (Rewrite.Compacted), and a cycle with a change built v4 on
// v3. The backup was then stored at v3's manifest key again, as prune's
// error advises when a version was rewritten meanwhile, the backup kept,
// and v2 was deleted with --allow-dependents. The chain check cut the chain
// at the mark, though v3's manifest is no longer the compaction, and
// checkRewrites holds only the parent's manifest to its record: the cycle
// built on a dataset that didn't restore ("fetch ancestor … NoSuchKey"). A
// mark cuts the chain only when the manifests listed are those recorded.
func TestRunOneSync_APutBackOverAMarkedCompactionBelowTheParentIsAFullVersion(t *testing.T) {
	e := newUploadEmulator(t)
	p, want, v2, v3, key := keptCompaction2051(t, e, true)
	want["d.dat"] = randomText(t, 5<<20+1<<19)
	touchFile(t, p.sourcePath, "d.dat", want["d.dat"], time.Now().Add(-time.Hour))
	res, err := runOneSync(context.Background(), p)
	require.NoError(t, err)
	require.False(t, res.NoChanges)
	require.Len(t, entryChain(t, p), 4, "v4 builds on v3, v2 and v1")
	require.Equal(t, v3, entryChain(t, p)[1])
	e.putObject(t, key, string(e.object(t, key+preCompactBackupSuffix)))
	assertDeleteSeen2051(t, e, p, want, v2)
}

// TestRunOneSync_APutBackOverTheMarkedParentIsAFullVersion is P1 with no
// change, so the marked version is the parent (#2054 review, P3), whose
// manifest checkRewrites holds to its record.
func TestRunOneSync_APutBackOverTheMarkedParentIsAFullVersion(t *testing.T) {
	e := newUploadEmulator(t)
	p, want, v2, _, key := keptCompaction2051(t, e, true)
	res, err := runOneSync(context.Background(), p)
	require.NoError(t, err)
	require.True(t, res.NoChanges)
	e.putObject(t, key, string(e.object(t, key+preCompactBackupSuffix)))
	assertDeleteSeen2051(t, e, p, want, v2)
}

// TestRunOneSync_ANonMD5PutBackOverACompactionIsAFullVersion pins #2054's
// review, P2 and P2e, and #2057 (P4). The backup was stored at v3's manifest
// key again as a multipart write, so its ETag is new, and its size is the
// backup's, as an SSE-KMS put-back's is. Judged by the backup's size alone,
// against the record of the balance's manifest (compactedRecorded,
// compactionOf) or the entry's stamp (rewrittenByCompaction, #1830), it was
// taken for the compaction: the cycle built on a dataset that didn't
// restore. A manifest at the backup's size is a copy of it, not a
// compaction, which folds in the versions it builds on.
func TestRunOneSync_ANonMD5PutBackOverACompactionIsAFullVersion(t *testing.T) {
	for _, c := range []struct {
		name     string
		balanced bool // a recorded balance rewrote v3 before the prune
		expired  bool // the cycle re-validates an expired entry
	}{
		{"of a recorded balance's manifest", true, false},              // P2
		{"of a recorded balance's manifest, at an expiry", true, true}, // P2e
		{"of the manifest stamped, with no balance", false, false},     // P4, #2057
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			p, want, v2, _, key := keptCompaction2051(t, e, c.balanced)
			e.putMultipart2051(t, key, e.object(t, key+preCompactBackupSuffix))
			require.NotEqual(t, etagOf(t, e, key+preCompactBackupSuffix), etagOf(t, e, key), "the put-back's ETag is new")
			if c.expired {
				expireEntry(t, p)
			}
			assertDeleteSeen2051(t, e, p, want, v2)
		})
	}
}

// TestRunOneSync_ACycleThatSeesANonMD5PutBackOverACompactionIsAFullVersion
// pins #2057 at checkRewrites. A cycle saw the multipart put-back of P2, at
// the backup's size, over v3's compaction, before v2 was deleted. Judged by
// the backup's size alone (compactionOf), it was recorded as a compaction
// of v3 (Rewrite.Compacted), as listed: the record then vouched for the
// put-back, and once v2 was deleted, the chain check cut the chain at the
// mark, the cycle reporting no change on a dataset that didn't restore. The
// put-back is no compaction: the cycle that sees it uploads a full version.
func TestRunOneSync_ACycleThatSeesANonMD5PutBackOverACompactionIsAFullVersion(t *testing.T) {
	e := newUploadEmulator(t)
	p, want, v2, _, key := keptCompaction2051(t, e, true)
	e.putMultipart2051(t, key, e.object(t, key+preCompactBackupSuffix))
	n := len(deletionTestVersions(t, e, p.prefix))
	res, err := runOneSync(context.Background(), p)
	require.NoError(t, err)
	t.Logf("warning: %s; note: %s; chain %v; rewrites %v", heartbeatWarning(res), res.CacheNote, entryChain(t, p),
		rewritesOf(t, p))
	assert.False(t, res.NoChanges, "the put-back isn't the compaction")
	assert.Equal(t, manifest.SyncTypeFull, res.SyncType)
	assert.Len(t, deletionTestVersions(t, e, p.prefix), n+1)
	out, err := runOut(t, NewDeleteCmd(), "s3://"+e.bucket+"/"+p.prefix+"/uploads/"+v2, "--yes", "--allow-dependents",
		"--region", testRegion)
	require.NoError(t, err, out)
	res, err = runOneSync(context.Background(), p)
	require.NoError(t, err)
	t.Logf("warning: %s; note: %s; chain %v", heartbeatWarning(res), res.CacheNote, entryChain(t, p))
	assertDatasetRestores(t, e, p.prefix, want)
}
