//go:build integration

package cmd

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// originalChunkOf is the key, under prefix, of the chunk of upload id that
// held name before a balance moved it: one of id's own chunks, not a
// rebalance one, that lists it.
func (e *uploadEmulator) originalChunkOf(t *testing.T, prefix, id, name string) string {
	t.Helper()
	m := e.manifestOf(t, prefix, id)
	_, _, i := e.fileChunk(t, m, name)
	for _, c := range m.Chunks {
		if strings.HasPrefix(c.S3Key, "uploads/"+id+"/") && !manifest.IsRebalanceChunkKey(m.Prefix, m.Bucket, c.S3Key) &&
			slices.Contains(c.FilePaths, m.Files[i].Path) {
			return prefix + "/" + c.S3Key
		}
	}
	t.Fatalf("no original chunk of %s in %s", name, id)
	return ""
}

// archiveGets answers each GET of key, while archived is set, as S3 answers
// one of a GLACIER object that isn't restored: 403 InvalidObjectState.
func archiveGets(t *testing.T, key string, archived *atomic.Bool) {
	t.Helper()
	proxyEndpoint(t, func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method != http.MethodGet || !archived.Load() || !strings.HasSuffix(r.URL.Path, "/"+key) {
			return false
		}
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(http.StatusForbidden)
		_, _ = fmt.Fprint(w, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>InvalidObjectState</Code>`+
			`<Message>The operation is not valid for the object's storage class</Message>`+
			`<StorageClass>GLACIER</StorageClass><RequestId>cargoship-test-2432</RequestId></Error>`)
		return true
	})
	cargoconfig.ClearGlobalCache()
	t.Cleanup(cargoconfig.ClearGlobalCache)
}

// TestPrune_AnArchivedOriginalIsRestoredFirst pins #2432 review finding 1,
// case B. v2's f000.dat holds v1's bytes, its original chunk is stored but
// archived, and v2's compaction backup is gone, so nothing tells the file's
// balance from v2's compaction and its content can't be read: ORDER UNKNOWN.
// The prune warned, merged the entry into v3's compaction, and deleted the
// archived original, the only object that could repair the file; once it
// was readable again, v3 read as PASS with v1's bytes. The prune now
// refuses, exit 1, nothing changed, and says to restore the original first.
// Restored, the check reads it: MISBALANCED, as it is when it isn't archived.
func TestPrune_AnArchivedOriginalIsRestoredFirst(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "prune-archived-original-2432"
	_, v2, _, dataset := misbalancedMidChain(t, e, prefix, false)
	original := e.originalChunkOf(t, prefix, v2, "f000.dat")
	e.deleteKeys(t, manifest.UploadKey(prefix, v2, manifest.ManifestFileNameGZ)+manifest.CompactionBackupSuffix)
	var archived atomic.Bool
	archived.Store(true)
	archiveGets(t, original, &archived)
	keys := e.keys(t, prefix)

	for _, args := range [][]string{{"--dry-run"}, {"--force"}} {
		out, err := e.pruneOut(t, prefix, dataset, args...)
		require.Error(t, err, "%v: the archived original isn't deleted\n%s", args, out)
		assert.Equal(t, 1, ExitCode(err), "%v", args)
		assert.Contains(t, out, "f000.dat ORDER UNKNOWN", "%v", args)
		assert.Contains(t, err.Error(), "Nothing was changed. Restore the archived objects the check needs first: "+
			original, "%v", args)
		assert.NotContains(t, out, "Delete: ", "%v", args)
		assert.Equal(t, keys, e.keys(t, prefix), "%v: nothing is stored or deleted", args)
	}

	archived.Store(false)
	out, err := e.pruneOut(t, prefix, dataset, "--dry-run")
	require.Error(t, err, out)
	assert.Contains(t, out, "f000.dat MISBALANCED: its bytes differ from those of its original chunk")
	assert.Contains(t, err.Error(), "refusing to prune: version "+v2+" holds 1 file(s)")
	assert.Equal(t, keys, e.keys(t, prefix))
}

// TestPruneAndDelete_CheckAKeptVersionThatHoldsARemovedVersionsBalance pins
// #2432 review finding 3, case D. A prune before v0.54.0 compacted v3 over
// v2 and stopped before its deletes, so v3 stands self-contained, names the
// chunk v2's old balance moved f000.dat into, and doesn't list f000.dat's
// original, v2's chunk. The guard checked only v2: once balance --repair
// repaired v2, as the refusal said, the prune deleted v2's original, the
// last copy of f000.dat's own bytes, and v3's f000.dat was UNRESOLVED and
// couldn't be repaired. delete --allow-dependents of v2 did the same. Both
// now check v3, of the files a balance of v2 moved, and refuse, exit 1,
// nothing changed, until v3's file is accepted.
func TestPruneAndDelete_CheckAKeptVersionThatHoldsARemovedVersionsBalance(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "prune-kept-depends-2432"
	_, v2, v3, dataset := misbalancedMidChain(t, e, prefix, false)
	compacted, err := compactVersion(context.Background(), io.Discard, e.s3, e.bucket, prefix, v3, dataset, time.Time{}, nil, nil, newPruneTrust(e.s3, nil, e.bucket, prefix, false, nil))
	require.NoError(t, err)
	require.True(t, compacted, "v3 stands compacted, as a prune that stopped leaves it")
	v2URL := "s3://" + e.bucket + "/" + prefix + "/uploads/" + v2
	v3URL := "s3://" + e.bucket + "/" + prefix + "/uploads/" + v3

	out, err := runOut(t, NewBalanceCmd(), v2URL, "--repair", "--execute", "--region", testRegion)
	require.NoError(t, err, out)
	require.Contains(t, out, "f000.dat REPAIRED")
	keys := e.keys(t, prefix)

	kept := "🔎 Version " + v3 + ", which the %s keeps, holds files a balance of version " + v2 + ", which it removes, moved"
	for _, args := range [][]string{{"--dry-run"}, {"--force"}} {
		out, err := e.pruneOut(t, prefix, dataset, args...)
		require.Error(t, err, "%v: v2's original isn't deleted under v3's entry\n%s", args, out)
		assert.Equal(t, 1, ExitCode(err), "%v", args)
		assert.Contains(t, out, fmt.Sprintf(kept, "prune"), "%v", args)
		assert.Contains(t, err.Error(), "refusing to prune: version "+v3+" holds 1 file(s)", "%v", args)
		assert.Contains(t, err.Error(), "cargoship balance "+v3URL+" --repair", "%v", args)
		assert.Equal(t, keys, e.keys(t, prefix), "%v: nothing is deleted", args)
	}
	// #2653: v1's root, whose chunk v2 names, is quiet, as delete takes it
	// only past orphanQuietPeriod.
	staleListing(t, nil)
	out, err = runOut(t, NewDeleteCmd(), v2URL, "--yes", "--allow-dependents", "--allow-dropping-files", "--region", testRegion)
	require.Error(t, err, out)
	assert.Equal(t, 1, ExitCode(err))
	assert.Contains(t, out, fmt.Sprintf(kept, "delete"))
	assert.Contains(t, err.Error(), "refusing to delete: version "+v3+" holds 1 file(s)")
	assert.Equal(t, keys, e.keys(t, prefix), "nothing is deleted")

	// Accepted as it is, v3 is marked checked, and the prune goes ahead.
	out, err = runOut(t, NewBalanceCmd(), v3URL, "--repair", "--execute", "--accept-unresolved", "--region", testRegion)
	require.NoError(t, err, out)
	out, err = e.pruneOut(t, prefix, dataset, "--force")
	require.NoError(t, err, out)
	out, err = runOut(t, NewVerifyCmd(), v3URL, "--deep", "--region", testRegion)
	require.NoError(t, err, out)
	assert.Regexp(t, `accepted as unresolved, as they are: \S.*/f000\.dat\n`, out)
}

// TestDelete_ACopyWarnsOnly pins #2432 review finding 2: delete's guard of
// the files a balance before v0.52.0 moved checks a copy, and warns, as
// balance --repair refuses to repair a copy. A copy in another bucket, or
// under another upload ID, was refused, its repair was refused too, and no
// flag got past both; a copy under another prefix was skipped, silently,
// though a move leaves the copy the only one.
func TestDelete_ACopyWarnsOnly(t *testing.T) {
	for _, tc := range []struct {
		name string
		// copyOf copies the dataset under prefix, and returns the copy's URL,
		// the args the delete takes, and how the copy differs.
		copyOf func(t *testing.T, e *uploadEmulator, prefix, kept string) (url string, args []string, copied string)
	}{
		{name: "another bucket", copyOf: func(t *testing.T, e *uploadEmulator, prefix, kept string) (string, []string, string) {
			to := e.bucket + "-copy"
			_, err := e.s3.CreateBucket(context.Background(), &s3.CreateBucketInput{Bucket: aws.String(to)})
			require.NoError(t, err)
			dropBucketAtCleanup(t, e.s3, to)
			for _, k := range e.keys(t, prefix) {
				_, err := e.s3.CopyObject(context.Background(), &s3.CopyObjectInput{Bucket: aws.String(to),
					CopySource: aws.String(e.bucket + "/" + k), Key: aws.String(k)})
				require.NoError(t, err)
			}
			return "s3://" + to + "/" + prefix + "/uploads/" + kept, nil,
				"its manifest records s3://" + e.bucket + "/" + prefix + " but was read from s3://" + to + "/" + prefix
		}},
		{name: "another prefix", copyOf: func(t *testing.T, e *uploadEmulator, prefix, kept string) (string, []string, string) {
			to := prefix + "-moved"
			for _, k := range e.keys(t, prefix) {
				_, err := e.s3.CopyObject(context.Background(), &s3.CopyObjectInput{Bucket: aws.String(e.bucket),
					CopySource: aws.String(e.bucket + "/" + k), Key: aws.String(to + strings.TrimPrefix(k, prefix))})
				require.NoError(t, err)
			}
			return "s3://" + e.bucket + "/" + to + "/uploads/" + kept, []string{"--allow-relocated"},
				"its manifest records s3://" + e.bucket + "/" + prefix + " but was read from s3://" + e.bucket + "/" + to
		}},
		{name: "another upload ID", copyOf: func(t *testing.T, e *uploadEmulator, prefix, kept string) (string, []string, string) {
			return e.copyUploadAs(t, prefix, kept, "20261215-copy2432"), []string{"--allow-relocated", "--allow-dependents"},
				"its manifest records upload ID " + kept
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			const prefix = "delete-copy-2432"
			_, kept, _ := misbalancedVersion(t, e, prefix, false, func() (map[string]string, []string, string) {
				return compactionRaceChain(t, e, prefix, 2, "--no-file-checksums")
			})
			url, args, copied := tc.copyOf(t, e, prefix, kept)
			originals := e.keys(t, prefix)
			// #2653: the root of the version prune deleted, whose chunk the
			// copy names, is quiet, as delete takes it only past
			// orphanQuietPeriod.
			staleListing(t, nil)
			copyID := url[strings.LastIndex(url, "/")+1:]

			out, err := runOut(t, NewDeleteCmd(), append([]string{url, "--dry-run", "--region", testRegion}, args...)...)
			assert.NotContains(t, out, "refusing to delete: version", "a copy isn't refused for its balanced files")
			assert.Contains(t, out, "⚠️  Version "+copyID+" is a copy ("+copied+"), and balance --repair refuses a copy")
			assert.Contains(t, out, "f000.dat MISBALANCED")
			if tc.name == "another upload ID" {
				// Its delete is refused for the files only it holds, as a
				// copy's of a whole dataset isn't (#1891).
				return
			}
			require.NoError(t, err, out)
			out, err = runOut(t, NewDeleteCmd(), append([]string{url, "--yes", "--region", testRegion}, args...)...)
			require.NoError(t, err, out)
			assert.Equal(t, originals, e.keys(t, prefix), "the original is untouched")
		})
	}
}

// TestPrune_RefusesACopysFilesUntilAccepted pins #2432's re-review, item 1
// (probe E). A prune of a copy in another bucket only warned of its
// MISBALANCED file, merged it into v3's compaction, and deleted v2's
// original chunk in the copy's bucket. verify --deep then reported the file
// UNRESOLVED, which nothing could repair: balance --repair refuses a copy,
// and if the dataset was moved, not copied, its own bytes were gone. Prune
// now refuses a copy's failing or order-unknown files, exit 1 with nothing
// changed, until --accept-unresolved, which records them in the
// compaction's mark. Delete only warns of a copy's (TestDelete_ACopyWarnsOnly).
func TestPrune_RefusesACopysFilesUntilAccepted(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "prune-copy-2432"
	_, v2, v3, dataset := misbalancedMidChain(t, e, prefix, false)
	to, copyKeys := e.copyToBucket(t, prefix)
	original := e.originalChunkOf(t, prefix, v2, "f000.dat")
	originals := e.keys(t, prefix)
	keys := copyKeys()
	require.Contains(t, keys, original, "the copy holds v2's original chunk")
	prune := func(args ...string) (string, error) {
		return e.pruneIn(t, to, prefix, dataset, args...)
	}

	for _, args := range [][]string{{"--dry-run"}, {"--force"}} {
		out, err := prune(args...)
		require.Error(t, err, "%v: a copy's file isn't merged, and its original deleted, unasked\n%s", args, out)
		assert.Equal(t, 1, ExitCode(err), "%v", args)
		assert.Contains(t, out, "f000.dat MISBALANCED", "%v", args)
		assert.Contains(t, err.Error(), "refusing to prune: version "+v2+", a copy (", "%v", args)
		assert.Contains(t, err.Error(), "balance --repair refuses a copy", "%v", args)
		assert.Contains(t, err.Error(), "run the prune again with --accept-unresolved", "%v", args)
		assert.NotContains(t, out, "Compacted upload", "%v", args)
		assert.Equal(t, keys, copyKeys(), "%v: nothing is stored or deleted", args)
	}

	out, err := prune("--force", "--accept-unresolved")
	require.NoError(t, err, out)
	assert.Contains(t, out, "⚠️  --accept-unresolved accepts the 1 file(s) of version "+v2+", a copy (")
	assert.Contains(t, out, "Compacted upload "+v3)
	m, err := manifest.DownloadFromS3(context.Background(), e.s3, to, prefix, v3)
	require.NoError(t, err)
	require.NotNil(t, m.RebalanceCheck, "the compaction is marked")
	require.Len(t, m.RebalanceCheck.Unresolved, 1, "and records the file it accepted")
	assert.True(t, strings.HasSuffix(m.RebalanceCheck.Unresolved[0], "/f000.dat"), m.RebalanceCheck.Unresolved)
	assert.Equal(t, originals, e.keys(t, prefix), "the original bucket is untouched")
}

// copyToBucket copies every object under prefix to a new bucket, which it
// returns, with a listing of that bucket's keys under prefix.
func (e *uploadEmulator) copyToBucket(t *testing.T, prefix string) (string, func() []string) {
	t.Helper()
	to := e.bucket + "-copy"
	_, err := e.s3.CreateBucket(context.Background(), &s3.CreateBucketInput{Bucket: aws.String(to)})
	require.NoError(t, err)
	dropBucketAtCleanup(t, e.s3, to)
	for _, k := range e.keys(t, prefix) {
		_, err := e.s3.CopyObject(context.Background(), &s3.CopyObjectInput{Bucket: aws.String(to),
			CopySource: aws.String(e.bucket + "/" + k), Key: aws.String(k)})
		require.NoError(t, err)
	}
	return to, func() []string {
		var keys []string
		p := s3.NewListObjectsV2Paginator(e.s3, &s3.ListObjectsV2Input{Bucket: aws.String(to), Prefix: aws.String(prefix + "/")})
		for p.HasMorePages() {
			page, err := p.NextPage(context.Background())
			require.NoError(t, err)
			for _, o := range page.Contents {
				keys = append(keys, aws.ToString(o.Key))
			}
		}
		return keys
	}
}

// pruneIn runs dataset prune --keep-last 1 of dataset under bucket and
// prefix, with args.
func (e *uploadEmulator) pruneIn(t *testing.T, bucket, prefix, dataset string, args ...string) (string, error) {
	t.Helper()
	return runOut(t, NewDatasetCmd(), append([]string{"prune", "s3://" + bucket + "/" + prefix, "--dataset-id", dataset,
		"--keep-last", "1", "--region", testRegion}, args...)...)
}

// TestPrune_ACopyWhoseCheckCantRunRefuses pins #2432 round-3 review, N1: a
// prune of a copy whose check can't run, here as S3 refuses the HEAD of
// v2's compaction backup, refuses, --accept-unresolved or not, as of any
// version: whether the copy holds such a file can't be told, and the prune
// would merge it and delete its original chunk in the copy's bucket. Only
// delete, which deletes none of a copy's originals but the version's own,
// warns of a copy's check that can't run.
func TestPrune_ACopyWhoseCheckCantRunRefuses(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "prune-copy-check-fails-2432"
	_, v2, v3, dataset := misbalancedMidChain(t, e, prefix, false)
	to, copyKeys := e.copyToBucket(t, prefix)
	original := e.originalChunkOf(t, prefix, v2, "f000.dat")
	keys := copyKeys()
	require.Contains(t, keys, original, "the copy holds v2's original chunk")
	bak := manifest.UploadKey(prefix, v2, manifest.ManifestFileNameGZ) + manifest.CompactionBackupSuffix
	proxyEndpoint(t, func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method != http.MethodHead || r.URL.Path != "/"+to+"/"+bak {
			return false
		}
		w.WriteHeader(http.StatusForbidden)
		return true
	})
	cargoconfig.ClearGlobalCache()
	t.Cleanup(cargoconfig.ClearGlobalCache)

	for _, args := range [][]string{{"--force"}, {"--force", "--accept-unresolved"}} {
		out, err := e.pruneIn(t, to, prefix, dataset, args...)
		require.Error(t, err, "%v: a copy whose check can't run isn't merged, and its original deleted\n%s", args, out)
		assert.Equal(t, 1, ExitCode(err), "%v", args)
		assert.Contains(t, err.Error(), "unable to check the files a balance of a release before v0.52.0 moved in "+
			"version "+v2+" (#1940), so nothing was changed", "%v", args)
		assert.NotContains(t, out, "Compacted upload "+v3, "%v", args)
		assert.Equal(t, keys, copyKeys(), "%v: nothing is stored or deleted", args)
	}
}

// TestCompactVersion_RefusesWhatItCantRecord pins #2432 re-review, item 4,
// in compactVersion (round-3 review, N2). The guard accepted v2's f000.dat,
// whose order can't be told, but v2 now holds a second entry naming the
// same rebalance chunk, which no check cleared: the merge can't be marked,
// and would read the accepted file as clean. The compaction refuses before
// it stores anything, and v3 still builds on v2.
func TestCompactVersion_RefusesWhatItCantRecord(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "compact-accept-unrecorded-2432"
	ctx := context.Background()
	_, v2, v3, dataset := misbalancedMidChain(t, e, prefix, true)
	_, err := e.s3.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(e.bucket),
		Key: aws.String(manifest.UploadKey(prefix, v2, manifest.ManifestFileNameGZ) + manifest.CompactionBackupSuffix)})
	require.NoError(t, err)
	m2 := e.manifestOf(t, prefix, v2)
	r, err := manifest.CheckRebalancedFiles(ctx, e.s3, m2, e.bucket, prefix)
	require.NoError(t, err)
	require.Len(t, r.OrderUnknown, 1)
	guarded := map[string]*manifest.MemberRebalanceCheck{v2: r.MemberCheck(true, false)}

	i := slices.IndexFunc(m2.Files, func(f manifest.FileEntry) bool { return strings.HasSuffix(f.Path, "/f000.dat") })
	require.GreaterOrEqual(t, i, 0)
	dup := m2.Files[i]
	dup.Path = strings.TrimSuffix(dup.Path, "f000.dat") + "f000-dup.dat"
	m2.Files = append(m2.Files, dup)
	require.NoError(t, m2.UploadToS3(ctx, e.s3, true))
	keys := e.keys(t, prefix)

	compacted, err := compactVersion(ctx, io.Discard, e.s3, e.bucket, prefix, v3, dataset, time.Time{}, guarded, nil, newPruneTrust(e.s3, nil, e.bucket, prefix, false, nil))
	require.Error(t, err)
	assert.False(t, compacted)
	assert.Contains(t, err.Error(), "compaction of "+v3+": --accept-unresolved accepted 1 file(s), such as ")
	assert.Contains(t, err.Error(), "/f000.dat, to be recorded as unresolved in the compaction")
	assert.Equal(t, keys, e.keys(t, prefix), "nothing is stored: no backup, no compaction")
	assert.Equal(t, v2, e.manifestOf(t, prefix, v3).PreviousManifestID, "v3 still builds on v2")
}

// TestRefuseUnrecordedAccepted pins #2432 re-review, item 4: the prune says
// a compaction records the files --accept-unresolved accepted as
// unresolved, which holds only when the compaction is marked. Unmarked, as
// when another file of the chain is left that no check cleared, the merge
// reads them as clean, so the compaction refuses.
func TestRefuseUnrecordedAccepted(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "prune-accept-unrecorded-2432"
	_, v2, v3, _ := misbalancedMidChain(t, e, prefix, true)
	_, err := e.s3.DeleteObject(context.Background(), &s3.DeleteObjectInput{Bucket: aws.String(e.bucket),
		Key: aws.String(manifest.UploadKey(prefix, v2, manifest.ManifestFileNameGZ) + manifest.CompactionBackupSuffix)})
	require.NoError(t, err)
	m2, m3 := e.manifestOf(t, prefix, v2), e.manifestOf(t, prefix, v3)
	r, err := manifest.CheckRebalancedFiles(context.Background(), e.s3, m2, e.bucket, prefix)
	require.NoError(t, err)
	require.Len(t, r.OrderUnknown, 1)
	chain := []*manifest.Manifest{m3, m2}
	accepted := map[string]*manifest.MemberRebalanceCheck{v2: r.MemberCheck(true, false)}

	merged := manifest.MergeChain(chain)
	err = refuseUnrecordedAccepted(merged, chain, accepted)
	require.Error(t, err, "unmarked, the merge would read the accepted file as clean")
	assert.Contains(t, err.Error(), "--accept-unresolved accepted 1 file(s), such as ")
	assert.Contains(t, err.Error(), "f000.dat, to be recorded as unresolved in the compaction")
	assert.Contains(t, err.Error(), "it isn't compacted")
	assert.NoError(t, refuseUnrecordedAccepted(merged, chain, map[string]*manifest.MemberRebalanceCheck{
		v2: r.MemberCheck(false, false)}), "nothing accepted")
	assert.NoError(t, refuseUnrecordedAccepted(merged, chain, nil), "no guard")

	c3, err := manifest.CheckMemberRebalanced(context.Background(), e.s3, m3, e.bucket, prefix)
	require.NoError(t, err)
	merged.RebalanceCheck = manifest.CompactionRebalanceCheck(merged, []*manifest.MemberRebalanceCheck{c3, accepted[v2]},
		time.Now(), "0.54.0")
	require.NotNil(t, merged.RebalanceCheck)
	assert.NoError(t, refuseUnrecordedAccepted(merged, chain, accepted), "the mark records it")
}
