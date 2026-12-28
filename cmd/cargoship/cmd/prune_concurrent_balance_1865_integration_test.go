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
// counted it. The plan counts it, and says what it is. #2035 review, M2
// (b): one S3 refuses, or quietly keeps, is the plan's too: the prune names
// it and fails, and its sweep, which leaves out what the plan holds, doesn't
// delete it again as one stored while the prune ran.
func TestPrune_TheChunksAFailedBalanceLeftArePlanned(t *testing.T) {
	for _, tc := range []struct {
		name string
		code string // what S3 does with the chunk: "" deletes it
	}{
		{name: "deleted"},
		{name: "refused", code: "AccessDenied"},
		{name: "kept quietly", code: keptQuietly},
	} {
		t.Run(tc.name, func(t *testing.T) {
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

			if tc.code != "" {
				pd := &partialDeleteEndpoint{}
				raceProxy(t, &raceStep{match: isObjectsDelete, every: true, serve: func(w http.ResponseWriter, r *http.Request, _ http.Handler) {
					pd.deleteObjects(w, r, e, map[string]string{left: tc.code})
				}})
			}
			out, err = e.pruneKeeping(t, prefix, dataset, 1)
			assert.Contains(t, out, planned)
			assert.NotContains(t, out, "stored while this prune ran", "it was there before the plan")
			if tc.code != "" {
				require.Error(t, err, out)
				assert.ErrorContains(t, err, left, "the chunk S3 didn't delete is named")
				assert.Contains(t, e.keys(t, prefix), left)
				return
			}
			require.NoError(t, err, out)
			assert.NotContains(t, e.keys(t, prefix), left)
			e.requireOnlyNamedBy(t, prefix, pruned, kept, out)
			restoresAll(t, "s3://"+e.bucket+"/"+prefix+"/uploads/"+kept, want)
		})
	}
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
// #2935: before the plan, the same listing tells whether an upload is stored
// inside that root, so the dry run is refused without
// --allow-nested-uploads, as the prune was already, at its listing of what
// it deletes (existingObjects).
func TestPrune_SaysWhenItCantListAPrunedVersion(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		once bool // deny only the listing once the deletes are done
	}{
		{name: "before the plan, in a dry run", args: []string{"--dry-run", "--" + allowNestedUploadsFlag}},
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
			if !tc.once {
				out, err := runOut(t, NewDatasetCmd(), "prune", "s3://"+e.bucket+"/"+prefix, "--dataset-id", dataset,
					"--keep-last", "1", "--region", testRegion, "--dry-run")
				require.Error(t, err, out)
				assert.ErrorContains(t, err, "unable to look for an upload stored inside the roots of the versions it removes")
			}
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

// TestPrune_SaysWhatItSweptUnderARootItCouldntListBeforeThePlan pins the
// #2035 review's M2 (c). The listing of a pruned version's root before the
// plan failed, so a chunk a failed balance left there wasn't in the plan;
// the listing once the deletes were done found it, and the sweep deleted it
// as one "a balance of a pruned version stored while this prune ran", which
// it wasn't. It says what it deleted: a balance's chunks that no manifest
// names, under a root the plan couldn't list.
func TestPrune_SaysWhatItSweptUnderARootItCouldntListBeforeThePlan(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "prune-unplanned-2035"
	want, ids, dataset := compactionRaceChain(t, e, prefix, 2)
	pruned, kept := ids[0], ids[1]
	left := prefix + "/uploads/" + pruned + "/shard-1/chunk-rebalance-2035.tar.zst"
	_, err := e.s3.PutObject(context.Background(), &s3.PutObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(left),
		Body: strings.NewReader("cargoship-test #2035 a failed balance's chunk")})
	require.NoError(t, err)
	deny := &raceStep{status: http.StatusForbidden, match: isListOf(prefix + "/uploads/" + pruned + "/")}
	raceProxy(t, deny)

	out, err := e.pruneKeeping(t, prefix, dataset, 1)
	deny.off.Store(true)
	require.True(t, deny.fired.Load(), "the listing before the plan was denied: %s", out)
	require.NoError(t, err, out)
	assert.Contains(t, out, "Warning: couldn't list the objects of pruned version "+pruned)
	assert.NotContains(t, out, "Also delete:", "the plan couldn't count it")
	assert.NotContains(t, out, "that a balance of a pruned version stored while this prune ran")
	assert.Contains(t, out, "  Also deleted 1 chunk(s) under the pruned versions that a balance wrote and no manifest "+
		"names, which the listing before the plan couldn't count (a balance that failed left them, or one stored "+
		"them while this prune ran).")
	assert.NotContains(t, e.keys(t, prefix), left)
	e.requireOnlyNamedBy(t, prefix, pruned, kept, out)
	restoresAll(t, "s3://"+e.bucket+"/"+prefix+"/uploads/"+kept, want)
}

// TestPrune_SaysHowManyChunksItsSweepCouldntDelete pins the #2035 review
// round 2's H8: the sweep's warning counts the chunks S3 didn't delete, of
// those it tried. Two a failed balance left under a pruned root, which the
// plan couldn't list; S3 refuses one.
func TestPrune_SaysHowManyChunksItsSweepCouldntDelete(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "prune-sweep-refused-2035"
	_, ids, dataset := compactionRaceChain(t, e, prefix, 2)
	pruned := ids[0]
	root := prefix + "/uploads/" + pruned + "/shard-1/"
	deleted, refused := root+"chunk-rebalance-2035.tar.zst", root+"chunk-rebalance-2036.tar.zst"
	for _, k := range []string{deleted, refused} {
		_, err := e.s3.PutObject(context.Background(), &s3.PutObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(k),
			Body: strings.NewReader("cargoship-test #2035 a failed balance's chunk")})
		require.NoError(t, err)
	}
	deny := &raceStep{status: http.StatusForbidden, match: isListOf(prefix + "/uploads/" + pruned + "/")}
	pd := &partialDeleteEndpoint{}
	refuse := &raceStep{match: isObjectsDelete, every: true, serve: func(w http.ResponseWriter, r *http.Request, _ http.Handler) {
		pd.deleteObjects(w, r, e, map[string]string{refused: "AccessDenied"})
	}}
	raceProxy(t, deny, refuse)

	out, _ := e.pruneKeeping(t, prefix, dataset, 1)
	deny.off.Store(true)
	refuse.off.Store(true)
	require.True(t, deny.fired.Load(), "the listing before the plan was denied: %s", out)
	assert.Contains(t, out, "  Also deleted 1 chunk(s) under the pruned versions that a balance wrote and no manifest names")
	assert.Contains(t, out, "Warning: couldn't delete 1 of those chunk(s); nothing names them")
	assert.Contains(t, out, "s3://"+e.bucket+"/"+refused)
	assert.NotContains(t, e.keys(t, prefix), deleted)
	assert.Contains(t, e.keys(t, prefix), refused)
}

// TestPrune_SweepsEachRootWhoseManifestItDeleted pins the #1981 review
// round 3's N1. A balance of a pruned version, v1, lands just before the
// deletes, and S3 refuses one planned key, as Object Lock does. Prune swept
// the roots only when every delete succeeded: it exited 1 naming that key,
// and left v1's balance chunks, named by nothing and never mentioned, where
// no later prune or delete finds them. It sweeps each pruned root whose
// manifest is gone, whatever happened to the other keys, and says what it
// leaves under a root whose manifest is still there; a prune run again once
// it can be deleted deletes them with the version. Round 4, L1: a quiet
// DeleteObjects lists only the keys it couldn't delete, so a 200 that
// deleted nothing and listed nothing read as every key deleted, and both
// roots were swept with both manifests still there. A root is swept only
// when its listing after the deletes shows no manifest of its version.
func TestPrune_SweepsEachRootWhoseManifestItDeleted(t *testing.T) {
	for _, tc := range []struct {
		name  string
		fail  func(ids []string, keys func(id string) []string) string // the key S3 refuses to delete
		empty bool                                                     // S3 answers 200, empty, and deletes nothing
	}{
		{name: "a data key of another pruned version is refused", fail: func(ids []string, keys func(string) []string) string {
			for _, k := range keys(ids[1]) {
				if strings.Contains(k, "/chunk-") {
					return k
				}
			}
			return ""
		}},
		{name: "the balanced version's manifest is refused", fail: func(ids []string, _ func(string) []string) string {
			return "/uploads/" + ids[0] + "/" + manifest.ManifestFileNameGZ
		}},
		{name: "S3 answers 200 with nothing deleted and nothing refused", empty: true, fail: func(ids []string, _ func(string) []string) string {
			return "/uploads/" + ids[0] + "/" + manifest.ManifestFileNameGZ
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			const prefix = "prune-partial-1981"
			want, ids, dataset := compactionRaceChain(t, e, prefix, 3)
			balanced, kept := ids[0], ids[2]
			refused := tc.fail(ids, func(id string) []string { return e.keysUnder(t, prefix, id) })
			require.NotEmpty(t, refused)

			var balanceOut string
			var balanceErr error
			pd := &partialDeleteEndpoint{}
			balance := &raceStep{match: isObjectsDelete, serve: func(w http.ResponseWriter, r *http.Request, _ http.Handler) {
				balanceOut, balanceErr = e.balanceNow(prefix, balanced)
				if tc.empty {
					_, _ = io.Copy(io.Discard, r.Body)
					w.Header().Set("Content-Type", "application/xml")
					_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?>` +
						`<DeleteResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"></DeleteResult>`))
					return
				}
				pd.deleteObjects(w, r, e, map[string]string{refused: "AccessDenied"})
			}}
			raceProxy(t, balance)

			out, err := e.pruneKeeping(t, prefix, dataset, 1)
			balance.off.Store(true)
			require.True(t, balance.fired.Load(), "the balance ran: %s", out)
			require.NoError(t, balanceErr, balanceOut)
			require.Contains(t, balanceOut, "Files moved:")
			if tc.empty {
				require.NotEmpty(t, e.keysUnder(t, prefix, ids[1]), "nothing was deleted: %s", out)
			} else {
				require.Error(t, err, out)
				assert.Contains(t, err.Error(), refused, "the refused key is named")
				assert.Contains(t, pd.refused[0], refused)
			}
			// #2035 review, M2 (a): v2 had no balance, so no chunk is left
			// with its manifest, stored or not, and nothing is said of it.
			assert.NotContains(t, out, "pruned version "+ids[1]+" is still stored")

			var left []string
			for _, k := range e.keysUnder(t, prefix, balanced) {
				if strings.Contains(k, "/chunk-rebalance-") {
					left = append(left, k)
				}
			}
			if strings.HasSuffix(refused, manifest.ManifestFileNameGZ) {
				// v1's manifest stays, and names the balance's chunks: they
				// stay with it, and are named.
				require.NotEmpty(t, left, out)
				assert.NotContains(t, out, "stored while this prune ran.")
				assert.Contains(t, out, "Warning: the manifest of pruned version "+balanced+" is still stored once this "+
					"prune's deletes are done, so the "+fmt.Sprint(len(left))+" chunk(s) a balance of it stored while "+
					"this prune ran are left with it")
				for _, k := range left {
					assert.Contains(t, out, "s3://"+e.bucket+"/"+k)
				}
				assert.Contains(t, out, "run prune again once it can be deleted")
				m := e.manifestOf(t, prefix, balanced)
				for _, k := range left {
					assert.True(t, slices.ContainsFunc(m.Chunks, func(c manifest.ChunkEntry) bool {
						return manifest.ResolveObjectKey(m.Prefix, m.Bucket, c.S3Key) == k
					}), "v1's manifest names %s", k)
				}

				// The advice holds: a prune run again, that S3 lets delete
				// v1's manifest, deletes v1 and the balance's chunks.
				out, err = e.pruneKeeping(t, prefix, dataset, 1)
				require.NoError(t, err, out)
				assert.NotContains(t, out, "is still stored")
				for _, k := range e.keysUnder(t, prefix, balanced) {
					assert.NotContains(t, k, "/chunk-rebalance-", "the balance's chunks are deleted: %s", out)
					assert.NotContains(t, k, "/manifest.json", "v1's manifest is deleted: %s", out)
				}
				e.requireOnlyNamedBy(t, prefix, balanced, kept, out)
			} else {
				assert.Empty(t, left, "the balance's chunks under v1's root are deleted: %s", out)
				assert.Contains(t, out, "that a balance of a pruned version stored while this prune ran.")
				e.requireOnlyNamedBy(t, prefix, balanced, kept, out)
			}
			restoresAll(t, "s3://"+e.bucket+"/"+prefix+"/uploads/"+kept, want)
		})
	}
}

// TestBalance_SaysWhenAPruneDeletedTheVersion pins the message of the #1981
// review round 3. A prune that removes the version a balance runs on, while
// the balance writes its chunks, deletes the version's manifest, and the
// balance's write of its own gets a 404. It said "another balance, or
// another writer, changed the manifest" and to run balance again, of a
// version there is no more. It says the version was deleted, and that
// there is nothing to run again.
func TestBalance_SaysWhenAPruneDeletedTheVersion(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "balance-pruned-1981"
	want, ids, dataset := compactionRaceChain(t, e, prefix, 2)
	pruned, kept := ids[0], ids[1]

	var pruneOut string
	var pruneErr error
	f := &balanceFaults{manifestKey: manifest.UploadKey(prefix, pruned, manifest.ManifestFileNameGZ),
		afterChunkPut: func(n int) {
			if n == 1 {
				pruneOut, pruneErr = e.pruneKeeping(t, prefix, dataset, 1)
			}
		}}
	out, err := e.rebalanceThrough(t, f, prefix, pruned)
	require.NoError(t, pruneErr, pruneOut)
	require.Error(t, err, out)
	t.Logf("error: %v", err)
	assert.Contains(t, err.Error(), "the manifest of "+pruned+" was deleted while this balance ran")
	assert.Contains(t, err.Error(), "there is nothing to run balance on again")
	assert.NotContains(t, err.Error(), "Run balance again")
	assert.NotContains(t, err.Error(), "another balance, or another writer")
	assert.Equal(t, []string{kept}, versionsUnder(t, e, prefix))
	for _, k := range e.keysUnder(t, prefix, pruned) {
		assert.NotContains(t, k, "/chunk-rebalance-", "the balance's chunks are deleted: %s", out)
	}
	e.requireOnlyNamedBy(t, prefix, pruned, kept, out)
	restoresAll(t, "s3://"+e.bucket+"/"+prefix+"/uploads/"+kept, want)
}
