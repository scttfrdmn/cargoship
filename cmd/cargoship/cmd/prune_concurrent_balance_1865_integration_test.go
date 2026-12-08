//go:build integration

package cmd

import (
	"context"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// isObjectsDelete picks a DeleteObjects request.
func isObjectsDelete(r *http.Request) bool {
	_, ok := r.URL.Query()["delete"]
	return r.Method == http.MethodPost && ok
}

// requireOnlyNamedBy fails t unless every object under upload pruned's root
// at prefix is one the stored manifest of upload kept names.
func (e *uploadEmulator) requireOnlyNamedBy(t *testing.T, prefix, pruned, kept, out string) {
	t.Helper()
	m := e.manifestOf(t, prefix, kept)
	named := map[string]bool{}
	for _, c := range m.Chunks {
		named[manifest.ResolveObjectKey(m.Prefix, m.Bucket, c.S3Key)] = true
	}
	for _, k := range e.keys(t, prefix+"/uploads/"+pruned) {
		assert.True(t, named[k], "%s is left under v1's root, and v2 doesn't name it: %s", k, out)
	}
}

// TestPrune_DeletesTheChunksABalanceOfAPrunedVersionStoredMeanwhile pins
// #1865. A balance of a version prune removes that lands while prune runs,
// once prune has planned, stores its new chunks under that version's root.
// Prune then deleted the version's manifest and the objects it had planned
// to, and left the balance's chunks: named by nothing, and billed. Prune
// lists the pruned versions' roots once its deletes are done, and deletes a
// balance's chunks that no manifest it keeps names. #1981 review: M13, a
// balance that lands before prune lists the versions again, whose manifest
// that listing has; and F3, one that lands after any listing before the
// deletes, as a balance's last chunk can.
func TestPrune_DeletesTheChunksABalanceOfAPrunedVersionStoredMeanwhile(t *testing.T) {
	for _, tc := range []struct {
		name  string
		after bool
		at    func(pruned, kept string) func(*http.Request) bool
	}{
		{name: "at the check of what the kept versions name", after: true, at: func(pruned, kept string) func(*http.Request) bool {
			var written atomic.Bool
			write, list := isManifestWrite(kept), isListOf("prune-balance-1865/uploads/"+pruned+"/")
			return func(r *http.Request) bool {
				if write(r) {
					written.Store(true)
					return false
				}
				return written.Load() && list(r)
			}
		}},
		{name: "before prune lists the versions again", after: true, at: func(string, string) func(*http.Request) bool {
			return isBackupMark
		}},
		{name: "just before the deletes", at: func(string, string) func(*http.Request) bool { return isObjectsDelete }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			const prefix = "prune-balance-1865"
			want, ids, dataset := compactionRaceChain(t, e, prefix, 2)
			pruned, kept := ids[0], ids[1]

			var balanceOut string
			var balanceErr error
			balance := &raceStep{after: tc.after, match: tc.at(pruned, kept),
				run: func(*http.Request) { balanceOut, balanceErr = e.balanceNow(prefix, pruned) }}
			raceProxy(t, balance)

			out, err := e.pruneKeeping(t, prefix, dataset, 1)
			balance.off.Store(true)
			require.True(t, balance.fired.Load(), "the balance ran: %s", out)
			require.NoError(t, balanceErr, balanceOut)
			require.Contains(t, balanceOut, "Files moved:")
			require.NoError(t, err, out)
			assert.Contains(t, out, "that a balance of a pruned version stored while this prune ran")
			assert.NotContains(t, out, "Also delete:", "nothing was left before the plan")
			e.requireOnlyNamedBy(t, prefix, pruned, kept, out)
			assert.Equal(t, []string{kept}, versionsUnder(t, e, prefix))
			restoresAll(t, "s3://"+e.bucket+"/"+prefix+"/uploads/"+kept, want)
		})
	}
}

// TestPrune_TheChunksAFailedBalanceLeftArePlanned pins the #1981 review's
// F4. A balance of a pruned version that failed left a new chunk, which no
// manifest names, under the version's root, before prune planned. Prune
// deleted it among the chunks "a balance of a pruned version stored while
// this prune ran", which it wasn't, and neither --dry-run nor the prompt
// counted it. The plan counts it, and says what it is.
func TestPrune_TheChunksAFailedBalanceLeftArePlanned(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "prune-leftover-1981"
	want, ids, dataset := compactionRaceChain(t, e, prefix, 2)
	pruned, kept := ids[0], ids[1]
	left := prefix + "/uploads/" + pruned + "/shard-1/chunk-rebalance-981.tar.zst"
	_, err := e.s3.PutObject(context.Background(), &s3.PutObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(left),
		Body: strings.NewReader("cargoship-test #1981 a failed balance's chunk")})
	require.NoError(t, err)

	const planned = "Also delete: 1 chunk(s) under the pruned versions that a balance wrote and no manifest names " +
		"(a balance that failed left them, or one is still running)."
	out, err := runOut(t, NewDatasetCmd(), "prune", "s3://"+e.bucket+"/"+prefix, "--dataset-id", dataset,
		"--keep-last", "1", "--dry-run", "--region", testRegion)
	require.NoError(t, err, out)
	assert.Contains(t, out, planned, "the dry run counts it")
	assert.Contains(t, e.keys(t, prefix), left, "a dry run deletes nothing")

	out, err = e.pruneKeeping(t, prefix, dataset, 1)
	require.NoError(t, err, out)
	assert.Contains(t, out, planned)
	assert.NotContains(t, out, "stored while this prune ran", "it was there before the plan")
	assert.NotContains(t, e.keys(t, prefix), left)
	e.requireOnlyNamedBy(t, prefix, pruned, kept, out)
	restoresAll(t, "s3://"+e.bucket+"/"+prefix+"/uploads/"+kept, want)
}

// TestPrune_ABalancedPrunedVersionsChunksAreThePlans pins the #1981
// review's M8. A version balanced before prune planned has its balance's
// chunks named by its manifest: the plan deletes those no kept version
// needs, and keeps the one the kept version reads a file from, which the
// compaction names. None is a chunk no manifest names, or one stored while
// prune ran.
func TestPrune_ABalancedPrunedVersionsChunksAreThePlans(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "prune-balanced-1981"
	want, ids, dataset := compactionRaceChain(t, e, prefix, 2)
	pruned, kept := ids[0], ids[1]
	balanceOut, err := e.balanceNow(prefix, pruned)
	require.NoError(t, err, balanceOut)
	require.Contains(t, balanceOut, "Files moved:")

	out, err := e.pruneKeeping(t, prefix, dataset, 1)
	require.NoError(t, err, out)
	assert.NotContains(t, out, "Also delete")
	e.requireOnlyNamedBy(t, prefix, pruned, kept, out)
	restoresAll(t, "s3://"+e.bucket+"/"+prefix+"/uploads/"+kept, want)
}

// TestPrune_KeepsWhatIsntABalancesChunkUnderAPrunedVersion pins the #1981
// review's M9: only a balance's chunks, shard-N/chunk-rebalance-M under a
// pruned version's root, are deleted beyond the plan. A user's file there,
// or the chunks of a dataset whose prefix is below that root, stay.
func TestPrune_KeepsWhatIsntABalancesChunkUnderAPrunedVersion(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "prune-foreign-1981"
	_, ids, dataset := compactionRaceChain(t, e, prefix, 2)
	pruned := ids[0]
	root := prefix + "/uploads/" + pruned + "/"
	foreign := []string{
		root + "notes.txt",
		root + "x/uploads/20261208-0123456789abcdef/shard-1/chunk-rebalance-1.tar.zst",
		root + "shard-1/x/chunk-rebalance-2.tar.zst",
		root + "shard-1/chunk-rebalance-3.tar.zst.part",
	}
	for _, k := range foreign {
		_, err := e.s3.PutObject(context.Background(), &s3.PutObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(k),
			Body: strings.NewReader("cargoship-test #1981 not prune's")})
		require.NoError(t, err)
	}

	// A balance of v1 lands just before the deletes, so prune lists v1's
	// root once they are done.
	balance := &raceStep{match: isObjectsDelete, run: func(*http.Request) { _, _ = e.balanceNow(prefix, pruned) }}
	raceProxy(t, balance)
	out, err := e.pruneKeeping(t, prefix, dataset, 1)
	balance.off.Store(true)
	require.NoError(t, err, out)
	assert.NotContains(t, out, "Also delete:")
	after := e.keys(t, prefix)
	for _, k := range foreign {
		assert.Contains(t, after, k, "prune deletes only a balance's chunks beyond its plan")
	}
}

// TestPrune_SaysWhenItCantListAPrunedVersion pins the warnings of a listing
// of a pruned version's root that fails, before the plan and once the
// deletes are done: a balance's chunks there, if any, are left in place.
func TestPrune_SaysWhenItCantListAPrunedVersion(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		once bool // deny only the listing once the deletes are done
	}{
		{name: "before the plan, in a dry run", args: []string{"--dry-run"}},
		{name: "once the deletes are done", args: []string{"--force"}, once: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			const prefix = "prune-unlisted-1981"
			want, ids, dataset := compactionRaceChain(t, e, prefix, 2)
			pruned, kept := ids[0], ids[1]
			list := isListOf(prefix + "/uploads/" + pruned + "/")
			var deleted atomic.Bool
			deny := &raceStep{every: true, status: http.StatusForbidden, match: func(r *http.Request) bool {
				if isObjectsDelete(r) {
					deleted.Store(true)
					return false
				}
				return list(r) && (!tc.once || deleted.Load())
			}}
			raceProxy(t, deny)
			out, err := runOut(t, NewDatasetCmd(), append([]string{"prune", "s3://" + e.bucket + "/" + prefix, "--dataset-id",
				dataset, "--keep-last", "1", "--region", testRegion}, tc.args...)...)
			deny.off.Store(true)
			require.NoError(t, err, out)
			assert.Contains(t, out, "Warning: couldn't list the objects of pruned version "+pruned+", so the chunks a "+
				"balance of it wrote that no manifest names, if any, are left in place")
			restoresAll(t, "s3://"+e.bucket+"/"+prefix+"/uploads/"+kept, want)
		})
	}
}
