//go:build integration

package cmd

import (
	"context"
	"crypto/rand"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// misbalancedMidChain is a dataset under prefix of three versions, synced
// with --no-file-checksums. A prune compacted v2, and a balance of a release
// from v0.31.0 to v0.51.1 then moved v2's f000.dat (oldBalance), reading
// v1's bytes from v1's chunk of the same ID (#1930). v3, synced since, changes
// only f001.dat, so it builds on v2's entry for f000.dat, and a prune keeping
// one version merges that entry into v3's compaction. want is what v3 holds;
// f000.dat as v2 stored it. With vacate, the balance vacated f000.dat's own
// chunk and deleted it.
func misbalancedMidChain(t *testing.T, e *uploadEmulator, prefix string, vacate bool) (want map[string]string, v2, v3, dataset string) {
	t.Helper()
	body := func(tag string) string {
		b := make([]byte, 16*1024)
		_, err := rand.Read(b)
		require.NoError(t, err)
		return tag + string(b)
	}
	sync := func(src string) {
		require.NoError(t, e.sync(t, src, prefix, "--shard-count", "4", "--no-file-checksums"))
	}
	touch := func(src, name, data string, after time.Duration) {
		p := filepath.Join(src, name)
		require.NoError(t, os.WriteFile(p, []byte(data), 0o600))
		mt := time.Now().Add(after)
		require.NoError(t, os.Chtimes(p, mt, mt))
	}
	want = map[string]string{"f000.dat": body("v1"), "f001.dat": body("v1")}
	src := writeSourceTree(t, want)
	sync(src)
	want["f000.dat"] = body("v2")
	touch(src, "f000.dat", want["f000.dat"], 10*time.Minute)
	sync(src)

	vs := deletionTestVersions(t, e, prefix)
	require.Len(t, vs, 2)
	v1 := vs[0]
	if v1.PreviousManifestID != "" {
		v1 = vs[1]
	}
	for _, v := range vs {
		if v.PreviousManifestID == v1.UploadID {
			v2 = v.UploadID
		}
	}
	require.NotEmpty(t, v2, "v2 builds on v1")
	ds, err := manifest.DatasetIDOf(t.Context(), v1, nil)
	require.NoError(t, err)
	dataset = ds

	v1Key, p, _ := e.fileChunk(t, v1, "f000.dat")
	_, v1Data := e.chunkMembers(t, v1Key)
	require.NotEmpty(t, v1Data[p], "v1's chunk holds f000.dat")
	out, err := e.pruneKeeping(t, prefix, dataset, 1)
	require.NoError(t, err, out)
	require.Contains(t, out, "Compacted upload "+v2)
	e.oldBalance(t, prefix, v2, v1Data[p], vacate)

	want["f001.dat"] = body("v3")
	touch(src, "f001.dat", want["f001.dat"], 20*time.Minute)
	sync(src)
	for _, v := range deletionTestVersions(t, e, prefix) {
		if v.PreviousManifestID == v2 {
			v3 = v.UploadID
		}
	}
	require.NotEmpty(t, v3, "v3 builds on v2")
	return want, v2, v3, dataset
}

// pruneOut runs dataset prune --keep-last 1 of dataset under prefix, with
// args, and returns what it printed and its error.
func (e *uploadEmulator) pruneOut(t *testing.T, prefix, dataset string, args ...string) (string, error) {
	t.Helper()
	return runOut(t, NewDatasetCmd(), append([]string{"prune", "s3://" + e.bucket + "/" + prefix,
		"--dataset-id", dataset, "--keep-last", "1", "--region", testRegion}, args...)...)
}

// TestPrune_RefusesToCompactOverAMisbalancedVersion pins #1940's guard, PR 5
// of its design. v2 holds f000.dat as v1's bytes, which a balance of a release
// from v0.31.0 to v0.51.1 stored after a prune compacted v2 (#1930), and its
// original chunk, which still holds v2's own bytes, is listed and stored, so
// balance --repair can point f000.dat back at it. A prune keeping only v3
// merged v2's entry into v3's compaction and deleted v2's objects that the
// compaction doesn't name, the original chunk among them, so the repair had
// nothing left to point at. Prune now checks the versions it removes or
// compacts as verify --deep does, and refuses one with a MISBALANCED or an
// UNRESOLVED file, in a dry run too, naming balance --repair, with nothing
// changed. Once the version is repaired, the prune goes ahead, and v3
// restores v2's own f000.dat.
func TestPrune_RefusesToCompactOverAMisbalancedVersion(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "prune-misbalanced-1940"
	want, v2, v3, dataset := misbalancedMidChain(t, e, prefix, false)
	v2URL := "s3://" + e.bucket + "/" + prefix + "/uploads/" + v2
	keys := e.keys(t, prefix)

	for _, args := range [][]string{{"--dry-run"}, {"--force"}} {
		out, err := e.pruneOut(t, prefix, dataset, args...)
		require.Error(t, err, "%v: a version with a MISBALANCED file isn't compacted over\n%s", args, out)
		assert.Equal(t, 1, ExitCode(err), "%v", args)
		assert.Contains(t, out, "f000.dat MISBALANCED: its bytes differ from those of its original chunk", "%v", args)
		assert.Contains(t, err.Error(), "refusing to prune: version "+v2+" holds 1 file(s)", "%v", args)
		assert.Contains(t, err.Error(), "cargoship balance "+v2URL+" --repair", "%v", args)
		assert.Contains(t, err.Error(), "Nothing was changed", "%v", args)
		assert.NotContains(t, out, "Compacted upload", "%v", args)
		assert.Equal(t, keys, e.keys(t, prefix), "%v: nothing is stored or deleted", args)
	}

	out, err := runOut(t, NewBalanceCmd(), v2URL, "--repair", "--execute", "--region", testRegion)
	require.NoError(t, err, out)
	require.Contains(t, out, "f000.dat REPAIRED")

	out, err = e.pruneOut(t, prefix, dataset, "--force")
	require.NoError(t, err, out)
	assert.Contains(t, out, "Compacted upload "+v3)
	v3URL := "s3://" + e.bucket + "/" + prefix + "/uploads/" + v3
	out, err = runOut(t, NewVerifyCmd(), v3URL, "--deep", "--region", testRegion)
	require.NoError(t, err, out)
	assert.NotContains(t, out, "MISBALANCED")
	restoresAll(t, v3URL, want)
}

// TestPrune_RefusesToCompactOverAnUnresolvedVersion: with f000.dat's original
// chunk vacated and deleted, nothing vouches for the bytes v2 holds as it
// (UNRESOLVED), and prune refuses to merge it until balance --repair
// --accept-unresolved marks v2 checked with it recorded as unresolved.
func TestPrune_RefusesToCompactOverAnUnresolvedVersion(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "prune-unresolved-1940"
	_, v2, v3, dataset := misbalancedMidChain(t, e, prefix, true)
	v2URL := "s3://" + e.bucket + "/" + prefix + "/uploads/" + v2

	out, err := e.pruneOut(t, prefix, dataset, "--force")
	require.Error(t, err, out)
	assert.Equal(t, 1, ExitCode(err))
	assert.Contains(t, out, "f000.dat UNRESOLVED")
	assert.Contains(t, err.Error(), "cargoship balance "+v2URL+" --repair --execute --accept-unresolved")
	assert.NotContains(t, out, "Compacted upload")

	out, err = runOut(t, NewBalanceCmd(), v2URL, "--repair", "--execute", "--accept-unresolved", "--region", testRegion)
	require.NoError(t, err, out)
	out, err = e.pruneOut(t, prefix, dataset, "--force")
	require.NoError(t, err, out)
	assert.Contains(t, out, "Compacted upload "+v3)
}

// TestPrune_RefusesAnOrderUnknownVersionUntilAccepted pins #2432 review
// finding 1. With v2's compaction backup gone too, when v2 was balanced can't
// be told and nothing vouches for f000.dat (ORDER UNKNOWN). The prune only
// warned (§5.1), merged the entry into v3's compaction, where it reads as
// clean, as v3 isn't compacted and nothing else names the chunk, and
// verify --deep of v3 then said PASS with no warning: a scheduled prune's
// stderr was the only trace. The prune now refuses, its dry run too, exit 1,
// with nothing changed, until --accept-unresolved, which records f000.dat
// in the merge's rebalance_check.unresolved, where verify --deep reports it.
func TestPrune_RefusesAnOrderUnknownVersionUntilAccepted(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "prune-order-unknown-1940"
	_, v2, v3, dataset := misbalancedMidChain(t, e, prefix, true)
	_, err := e.s3.DeleteObject(context.Background(), &s3.DeleteObjectInput{Bucket: aws.String(e.bucket),
		Key: aws.String(manifest.UploadKey(prefix, v2, manifest.ManifestFileNameGZ) + manifest.CompactionBackupSuffix)})
	require.NoError(t, err)
	keys := e.keys(t, prefix)

	for _, args := range [][]string{{"--dry-run"}, {"--force"}} {
		out, err := e.pruneOut(t, prefix, dataset, args...)
		require.Error(t, err, "%v: an order-unknown file isn't merged unasked\n%s", args, out)
		assert.Equal(t, 1, ExitCode(err), "%v", args)
		assert.Contains(t, out, "f000.dat ORDER UNKNOWN", "%v", args)
		assert.Contains(t, err.Error(), "refusing to prune: version "+v2+" holds 1 file(s) that such a balance moved, "+
			"whose balance can't be ordered", "%v", args)
		assert.Contains(t, err.Error(), "run the prune again with --accept-unresolved", "%v", args)
		assert.Contains(t, err.Error(), "Nothing was changed", "%v", args)
		assert.NotContains(t, out, "Compacted upload", "%v", args)
		assert.Equal(t, keys, e.keys(t, prefix), "%v: nothing is stored or deleted", args)
	}

	out, err := e.pruneOut(t, prefix, dataset, "--force", "--accept-unresolved")
	require.NoError(t, err, out)
	assert.Contains(t, out, "⚠️  --accept-unresolved accepts the 1 file(s) of version "+v2+" whose order can't be told: ")
	assert.Contains(t, out, "f000.dat. The prune records them as unresolved in the compaction of version "+v3)
	assert.Contains(t, out, "Compacted upload "+v3)
	merged := e.manifestOf(t, prefix, v3)
	require.NotNil(t, merged.RebalanceCheck, "the compaction is marked")
	require.Len(t, merged.RebalanceCheck.Unresolved, 1)
	assert.True(t, strings.HasSuffix(merged.RebalanceCheck.Unresolved[0], "/f000.dat"), merged.RebalanceCheck.Unresolved)

	v3URL := "s3://" + e.bucket + "/" + prefix + "/uploads/" + v3
	out, err = runOut(t, NewVerifyCmd(), v3URL, "--deep", "--region", testRegion)
	require.NoError(t, err, out)
	assert.Contains(t, out, v3+": marked checked by ")
	assert.Contains(t, out, "accepted as unresolved, as they are: "+merged.RebalanceCheck.Unresolved[0]+"\n")
	assert.Contains(t, out, "⚠️  accepted as unresolved: 1 moved files: "+merged.RebalanceCheck.Unresolved[0]+".")
}

// TestPruneAndDelete_ACheckThatCantRunRefuses: when S3 refuses a read the
// check needs, here the HEAD of v2's compaction backup, whether v2 holds such
// a file can't be told, so prune and delete refuse, exit 1, with nothing
// changed. The compaction's own check of its versions (#1940 design, §6)
// only warned and left the merge unmarked, and the prune went ahead.
func TestPruneAndDelete_ACheckThatCantRunRefuses(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "prune-check-fails-1940"
	_, v2, v3, dataset := misbalancedMidChain(t, e, prefix, false)
	bak := manifest.UploadKey(prefix, v2, manifest.ManifestFileNameGZ) + manifest.CompactionBackupSuffix
	proxyEndpoint(t, func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method != http.MethodHead || !strings.HasSuffix(r.URL.Path, "/"+bak) {
			return false
		}
		w.WriteHeader(http.StatusForbidden)
		return true
	})
	cargoconfig.ClearGlobalCache()
	t.Cleanup(cargoconfig.ClearGlobalCache)
	keys := e.keys(t, prefix)

	out, err := e.pruneOut(t, prefix, dataset, "--force")
	require.Error(t, err, out)
	assert.Equal(t, 1, ExitCode(err))
	assert.Contains(t, err.Error(), "unable to check the files a balance of a release before v0.52.0 moved in "+
		"version "+v2+" (#1940), so nothing was changed")
	assert.NotContains(t, out, "Compacted upload "+v3)
	assert.Equal(t, keys, e.keys(t, prefix), "nothing is stored or deleted")

	// v3 builds on v2, so delete's guard of the chain refuses it with
	// --allow-dependents only; it reads v2's backup before that.
	url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + v2
	// #2653: v1's root, whose chunk v2 names, is quiet, as delete takes it
	// only past orphanQuietPeriod.
	staleListingTo(t, os.Getenv("AWS_ENDPOINT_URL"), nil)
	out, err = runOut(t, NewDeleteCmd(), url, "--yes", "--allow-dependents", "--region", testRegion)
	require.Error(t, err, out)
	assert.Equal(t, 1, ExitCode(err))
	assert.Contains(t, err.Error(), "unable to check the files a balance of a release before v0.52.0 moved in "+
		"version "+v2)
	assert.Equal(t, keys, e.keys(t, prefix), "nothing is deleted")
}

// TestPrune_AVersionBalancedWhilePlainIsPrunedAsBefore: a balance of a
// release from v0.31.0 to v0.51.1 of a version no prune had compacted read
// each file from that version's own chunks, which its chunk IDs name
// uniquely, so the guard doesn't fire (#1940 design, condition 1).
func TestPrune_AVersionBalancedWhilePlainIsPrunedAsBefore(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "prune-balanced-plain-1940"
	_, ids, dataset := compactionRaceChain(t, e, prefix, 3, "--no-file-checksums")
	v2 := e.manifestOf(t, prefix, ids[1])
	k, p, _ := e.fileChunk(t, v2, "f000.dat")
	_, own := e.chunkMembers(t, k)
	e.oldBalance(t, prefix, ids[1], own[p], false)

	out, err := e.pruneOut(t, prefix, dataset, "--force")
	require.NoError(t, err, out)
	assert.Contains(t, out, "Compacted upload "+ids[2])
	assert.NotContains(t, out, "refusing to prune")
	assert.NotContains(t, out, "order unknown")
}

// TestDelete_RefusesAMisbalancedVersion: delete checks the version it
// removes as verify --deep does, and refuses one with a MISBALANCED or an
// UNRESOLVED file, its dry run too, exit 1, naming balance --repair, with
// nothing deleted (#1940 design, PR 5). Once it is repaired, or its files
// accepted as unresolved, the delete goes ahead. #2432: an ORDER UNKNOWN
// file, which only warned, refuses too, until delete --accept-unresolved.
func TestDelete_RefusesAMisbalancedVersion(t *testing.T) {
	for _, tc := range []struct {
		name       string
		vacate     bool     // the original chunk is gone
		dropBackup bool     // and the compaction's backup
		says       string   // what the check prints of f000.dat
		repair     []string // the balance that gets the delete past it
		accept     bool     // or delete --accept-unresolved
	}{
		{name: "misbalanced", says: "f000.dat MISBALANCED", repair: []string{"--repair", "--execute"}},
		{name: "unresolved", vacate: true, says: "f000.dat UNRESOLVED",
			repair: []string{"--repair", "--execute", "--accept-unresolved"}},
		{name: "order unknown", vacate: true, dropBackup: true, says: "f000.dat ORDER UNKNOWN", accept: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			const prefix = "delete-misbalanced-1940"
			_, kept, _ := misbalancedVersion(t, e, prefix, tc.vacate, func() (map[string]string, []string, string) {
				return compactionRaceChain(t, e, prefix, 2, "--no-file-checksums")
			})
			if tc.dropBackup {
				_, err := e.s3.DeleteObject(context.Background(), &s3.DeleteObjectInput{Bucket: aws.String(e.bucket),
					Key: aws.String(manifest.UploadKey(prefix, kept, manifest.ManifestFileNameGZ) + manifest.CompactionBackupSuffix)})
				require.NoError(t, err)
			}
			url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + kept
			manifestKey := manifest.UploadKey(prefix, kept, manifest.ManifestFileNameGZ)
			keys := e.keys(t, prefix)
			require.Contains(t, keys, manifestKey)
			// #2653: the root of the version prune deleted, whose chunk
			// the version names, is quiet, as delete takes it only past
			// orphanQuietPeriod.
			staleListing(t, nil)

			out, err := runOut(t, NewDeleteCmd(), url, "--dry-run", "--region", testRegion)
			require.Error(t, err, out)
			assert.Equal(t, 1, ExitCode(err))
			assert.Contains(t, out, tc.says)
			assert.Contains(t, out, "⛔ This delete would be REFUSED: refusing to delete: version "+kept+" holds 1 file(s)")
			if tc.accept {
				assert.Contains(t, out, "run the delete again with --accept-unresolved")
			} else {
				assert.Contains(t, out, "cargoship balance "+url+" --repair")
			}

			out, err = runOut(t, NewDeleteCmd(), url, "--yes", "--region", testRegion)
			require.Error(t, err, out)
			assert.Equal(t, 1, ExitCode(err))
			assert.Contains(t, err.Error(), "refusing to delete: version "+kept+" holds 1 file(s)")
			assert.Contains(t, err.Error(), "Nothing was changed")
			assert.Equal(t, keys, e.keys(t, prefix), "nothing is deleted")

			args := []string{url, "--yes", "--region", testRegion}
			if tc.accept {
				out, err = runOut(t, NewDeleteCmd(), append(args, "--accept-unresolved")...)
				require.NoError(t, err, out)
				assert.Contains(t, out, "⚠️  --accept-unresolved accepts the 1 file(s) of version "+kept+" whose order "+
					"can't be told: ")
				assert.Contains(t, out, "f000.dat. The delete deletes them with their version (#2432).")
				assert.NotContains(t, e.keys(t, prefix), manifestKey, "the version is deleted")
				return
			}
			out, err = runOut(t, NewBalanceCmd(), append([]string{url, "--region", testRegion}, tc.repair...)...)
			require.NoError(t, err, out)
			out, err = runOut(t, NewDeleteCmd(), args...)
			require.NoError(t, err, out)
			assert.NotContains(t, e.keys(t, prefix), manifestKey, "the version is deleted")
		})
	}
}
