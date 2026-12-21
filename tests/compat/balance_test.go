//go:build compat

package compat

import (
	"context"
	"crypto/rand"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
)

// balanceRelease is the release whose balance the lane runs, the last before
// a balance records its chunks as an accrual entry of their own (#1473).
const balanceRelease = "v0.51.1"

// balancedPrefix is where the balance cases upload, in the store's data
// bucket.
const balancedPrefix = "bal"

// chunkedUpload uploads six random files with bin over four shards in
// STANDARD_IA for project p, always chunked, so a balance at a threshold of
// 1.01 moves some of them, and returns the upload's ID.
//
// The first file is 8 KiB and the others 16 KiB, so a balance of this build
// after the release's still lowers the imbalance: the release's leaves the
// 8 KiB file and two others in one shard (1.82x), and this build's moves the
// 8 KiB file (1.45x). Six 16 KiB files the release leaves two to a shard
// (1.33x), which no move of a whole file lowers, so since #2629 this build's
// balance moves nothing there.
func (s *budgetStore) chunkedUpload(t *testing.T, bin string) string {
	t.Helper()
	src := filepath.Join(s.work, "balance-src")
	require.NoError(t, os.MkdirAll(src, 0o755))
	for i := range 6 {
		size := 16 << 10
		if i == 0 {
			size = 8 << 10
		}
		buf := make([]byte, size)
		_, err := rand.Read(buf)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(src, fmt.Sprintf("f%03d.dat", i)), buf, 0o600))
	}
	s.run(t, bin, "upload", src, "s3://"+s.data+"/"+balancedPrefix, "--region", "us-east-1", "--project", "p",
		"--direct-upload=false", "--shard-count", "4", "--storage-class", "STANDARD_IA")
	ids := map[string]bool{}
	for _, k := range s.dataKeys(t) {
		if rest, ok := strings.CutPrefix(k, balancedPrefix+"/uploads/"); ok {
			id, _, _ := strings.Cut(rest, "/")
			ids[id] = true
		}
	}
	require.Len(t, ids, 1, "one upload")
	for id := range ids {
		return id
	}
	return ""
}

// dataKeys is every key in s's data bucket.
func (s *budgetStore) dataKeys(t *testing.T) []string {
	t.Helper()
	var keys []string
	p := s3.NewListObjectsV2Paginator(s3Client(), &s3.ListObjectsV2Input{Bucket: aws.String(s.data)})
	for p.HasMorePages() {
		page, err := p.NextPage(context.Background())
		require.NoError(t, err)
		for _, o := range page.Contents {
			keys = append(keys, aws.ToString(o.Key))
		}
	}
	return keys
}

// balanceChunkKeys is the keys of s's data bucket that are a balance's
// chunks.
func (s *budgetStore) balanceChunkKeys(t *testing.T) map[string]bool {
	t.Helper()
	out := map[string]bool{}
	for _, k := range s.dataKeys(t) {
		if strings.HasPrefix(path.Base(k), "chunk-rebalance-") {
			out[k] = true
		}
	}
	return out
}

// balance runs bin's `balance --execute --yes --threshold 1.01` of upload id,
// which balances it again however it is laid out, and fails t unless it
// wrote a chunk. It returns the binary's output.
func (s *budgetStore) balance(t *testing.T, bin, id string) string {
	t.Helper()
	before := s.balanceChunkKeys(t)
	out := s.run(t, bin, "balance", "s3://"+s.data+"/"+balancedPrefix+"/uploads/"+id, "--region", "us-east-1",
		"--execute", "--yes", "--threshold", "1.01")
	wrote := false
	for k := range s.balanceChunkKeys(t) {
		wrote = wrote || !before[k]
	}
	require.True(t, wrote, "%s's balance wrote chunks:\n%s", binName(bin), out)
	return out
}

// reconcile runs this build's `budget reconcile --json` of project p over
// the balanced upload's prefix, which its adopted entry has no location to
// name, with args, and returns its report.
//
// It runs in a later second than what it follows: a release dates its record
// to the nanosecond, and an S3 store's clock, which dates the snapshot, to
// the second, so in the same second a reconcile finds the record, or a close
// or entry dated at the store's clock, at or after its snapshot and leaves it
// as recent.
func (s *budgetStore) reconcile(t *testing.T, args ...string) cost.ReconcileReport {
	t.Helper()
	time.Sleep(time.Until(time.Now().Truncate(time.Second).Add(1100 * time.Millisecond)))
	out := s.run(t, currentBin, append([]string{"budget", "reconcile", "p", "--json", "--min-age", "0s", "--region", "us-east-1",
		"--location", "s3://" + s.data + "/" + balancedPrefix}, args...)...)
	var rep cost.ReconcileReport
	require.NoError(t, decodeJSON(out, &rep), out)
	return rep
}

// assertNoSharedClass checks rep leaves no entry open as sharing its class
// with another.
func assertNoSharedClass(t *testing.T, rep cost.ReconcileReport, did string) {
	t.Helper()
	for _, sk := range rep.Skipped {
		assert.NotEqual(t, cost.ReconcileSharedClass, sk.Code, "after %s: %+v", did, sk)
	}
}

// assertReconcilesClean checks a reconcile changes nothing and leaves
// nothing as it is, after what did.
func (s *budgetStore) assertReconcilesClean(t *testing.T, did string) {
	t.Helper()
	rep := s.reconcile(t)
	assert.Empty(t, rep.Changes, "after %s the ledger holds what is stored", did)
	assert.Empty(t, rep.Skipped, "after %s every entry is judged", did)
	assert.Positive(t, rep.Unchanged, "after %s", did)
}

// TestOldBinaryBalanceIsTheUploadsOwn: an upload a release balanced before
// #1473 keeps its balance's chunks in the upload's own entry, as nothing
// recorded them apart. This build reconciles it without leaving an entry
// open as sharing its class with another: it counts them in the upload's
// own, and says so. A balance of this build then opens its cohort, and a
// release's balance after that, which records nothing, is reconciled the
// same way.
func TestOldBinaryBalanceIsTheUploadsOwn(t *testing.T) {
	old := releasedBinary(t, balanceRelease)
	for _, kind := range []string{"local", "s3"} {
		t.Run(kind, func(t *testing.T) {
			s := newBudgetStore(t, kind)
			id := s.chunkedUpload(t, old)
			s.balance(t, old, id)

			rep := s.reconcile(t)
			assertNoSharedClass(t, rep, binName(old)+"'s balance")
			require.Len(t, rep.Unattributed, 1, "%s's balance chunks are reported", binName(old))
			assert.Equal(t, id, rep.Unattributed[0].UploadID)
			assert.Positive(t, rep.Unattributed[0].Objects)
			require.NotEmpty(t, rep.Changes, "the adopted entry is measured")
			require.True(t, s.reconcile(t, "--apply").Written)
			s.assertReconcilesClean(t, binName(old)+"'s balance")
			entries := s.storedAccrual(t)
			require.Len(t, entries, 1, "the upload's own entry, and no other")
			for _, e := range entries {
				assert.Nil(t, e.Chunks, "%s's balance chunks are the upload's own", binName(old))
			}

			out := s.balance(t, currentBin, id)
			assert.Contains(t, out, "Budget store: opened an accrual entry for the", out)
			s.assertReconcilesClean(t, "this build's balance")
			cohorts := 0
			for _, e := range s.storedAccrual(t) {
				if e.Origin == cost.AccrualRebalanced {
					cohorts++
					assert.NotNil(t, e.Chunks)
				}
			}
			assert.Equal(t, 1, cohorts, "this build's balance opened its cohort")

			s.balance(t, old, id)
			assertNoSharedClass(t, s.reconcile(t), binName(old)+"'s balance after this build's")
			s.reconcile(t, "--apply")
			s.assertReconcilesClean(t, binName(old)+"'s balance after this build's")
		})
	}
}
