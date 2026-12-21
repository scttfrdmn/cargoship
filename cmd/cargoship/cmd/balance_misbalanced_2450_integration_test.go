//go:build integration

package cmd

import (
	"context"
	"crypto/rand"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestBalance_RefusesAMisbalancedVersionUntilRepaired pins #2450. A balance
// of a release from v0.31.0 to v0.51.1 stored another version's bytes as
// f000.dat (#1930), which verify --deep reports MISBALANCED and balance
// --repair points back at its original chunk. Only --repair checked the
// version: a plain balance --execute moved it, and the files beside it, and
// deleted the chunks it vacated, which can be the chunk that holds the
// file's own bytes, the one its repair reads, as prune and delete, which
// refuse such a version since #2432, would. Balance --execute refuses it
// too, before it writes anything, and --dry-run says it would; neither
// changes anything, and --accept-unresolved, which accepts no failing file,
// doesn't change that. Once balance --repair --execute has repaired it, and
// marked it checked, the balance goes on, and restores byte-identical.
//
// #2658: a balance that would move nothing isn't checked, so the kept
// version lists two files of its own, in one shard (ownPairChain), and a
// balance moves one.
func TestBalance_RefusesAMisbalancedVersionUntilRepaired(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "balance-misbalanced-2450"
	want, kept, _ := misbalancedVersion(t, e, prefix, false, func() (map[string]string, []string, string) {
		return ownPairChain(t, e, prefix)
	})
	url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + kept
	before := objectsUnder2090(t, e.s3, e.bucket, prefix)

	for _, args := range [][]string{{"--dry-run"}, {"--execute", "--yes"}, {"--execute", "--yes", "--accept-unresolved"}} {
		out, err := runOut(t, NewBalanceCmd(), append([]string{url, "--region", testRegion}, args...)...)
		require.Error(t, err, "%v:\n%s", args, out)
		assert.Equal(t, ExitError, ExitCode(err), "%v: %v", args, err)
		assert.Contains(t, out, "f000.dat MISBALANCED: its bytes differ from those of its original chunk", "%v", args)
		assert.Contains(t, out+err.Error(), "refusing to balance: version "+kept+" holds 1 file(s) that a balance "+
			"of a release from v0.31.0 to v0.51.1 moved and verify --deep fails", "%v", args)
		assert.Contains(t, out+err.Error(), "`cargoship balance "+url+" --repair`, then the same with --execute", "%v", args)
		assert.Equal(t, before, objectsUnder2090(t, e.s3, e.bucket, prefix), "%v: nothing written or deleted", args)
		if args[0] == "--dry-run" {
			assert.Contains(t, out, "Dry Run Results", "the dry run shows its plan")
			assert.Contains(t, out, "⛔ This balance --execute would be REFUSED: refusing to balance")
		}
	}

	// An upload --threshold calls balanced isn't checked: nothing is moved,
	// and nothing deleted.
	for _, args := range [][]string{{"--dry-run"}, {"--execute", "--yes"}} {
		out, err := runOut(t, NewBalanceCmd(), append([]string{url, "--threshold", "10", "--region", testRegion}, args...)...)
		require.NoError(t, err, "%v:\n%s", args, out)
		assert.Contains(t, out, "No rebalancing needed", "%v", args)
		assert.NotContains(t, out, "MISBALANCED", "%v", args)
	}

	out, err := runOut(t, NewBalanceCmd(), url, "--repair", "--execute", "--region", testRegion)
	require.NoError(t, err, out)
	require.Contains(t, out, "f000.dat REPAIRED")

	out, err = runOut(t, NewBalanceCmd(), url, "--execute", "--yes", "--region", testRegion)
	require.NoError(t, err, "a version marked checked isn't checked again:\n%s", out)
	assert.NotContains(t, out, "refusing to balance")
	assert.Contains(t, out, "Files moved:")
	requireMovedFiles(t, out)
	restoresAll(t, url, want)
}

// ownPairChain is the chain the #2450 tests balance (#2658), of two
// versions. As compactionRaceChain's, the second changes f000.dat, and
// f002.dat stays in the first version's chunk. The second also stores
// f001.dat again, as a sync does a file whose mtime alone changed: its bytes
// are the first version's, and its mtime half a second later. So it lists two
// files of its own, in one chunk of one shard, for a balance to move: a
// balance moves only a version's own files (#2659), and nothing that doesn't
// lower the imbalance (#2629). When a balance before v0.52.0 vacated that
// chunk (misbalancedVersion), the content check clears f001.dat by the first
// version's chunk, which holds it with its size, mtime and bytes, so f000.dat
// is the one file it reports. f000.dat, the smaller, is the file a balance
// moves first.
func ownPairChain(t *testing.T, e *uploadEmulator, prefix string) (want map[string]string, ids []string, dataset string) {
	t.Helper()
	body := func(tag string, size int) string {
		b := make([]byte, size)
		_, err := rand.Read(b)
		require.NoError(t, err)
		return tag + string(b)
	}
	want = map[string]string{"f000.dat": body("v1", 8<<10), "f001.dat": body("v1", 16<<10), "f002.dat": body("v1", 16<<10)}
	src := writeSourceTree(t, want)
	// A whole second, which the chunk's tar header holds as it is.
	at := time.Now().Truncate(time.Second).Add(-time.Hour)
	for name := range want {
		require.NoError(t, os.Chtimes(filepath.Join(src, name), at, at))
	}
	args := []string{"--shard-count", "4", "--no-file-checksums"}
	require.NoError(t, e.sync(t, src, prefix, args...))
	want["f000.dat"] = body("v2", 8<<10)
	require.NoError(t, os.WriteFile(filepath.Join(src, "f000.dat"), []byte(want["f000.dat"]), 0o600))
	require.NoError(t, os.Chtimes(filepath.Join(src, "f000.dat"), at.Add(10*time.Minute), at.Add(10*time.Minute)))
	require.NoError(t, os.Chtimes(filepath.Join(src, "f001.dat"), at.Add(500*time.Millisecond), at.Add(500*time.Millisecond)))
	require.NoError(t, e.sync(t, src, prefix, args...))

	vs := deletionTestVersions(t, e, prefix)
	require.Len(t, vs, 2)
	for _, v := range vs {
		if v.PreviousManifestID == "" {
			ids = append([]string{v.UploadID}, ids...)
		} else {
			ids = append(ids, v.UploadID)
		}
	}
	v2 := e.manifestOf(t, prefix, ids[1])
	require.Equal(t, ids[0], v2.PreviousManifestID, "the versions are one chain")
	k0, _, _ := e.fileChunk(t, v2, "f000.dat")
	k1, _, _ := e.fileChunk(t, v2, "f001.dat")
	require.Contains(t, k0, "/uploads/"+ids[1]+"/", "the second version stored f000.dat")
	require.Equal(t, k0, k1, "and f001.dat again, in the same chunk")
	dataset, err := manifest.DatasetIDOf(t.Context(), vs[0], nil)
	require.NoError(t, err)
	return want, ids, dataset
}

// TestBalance_AnOrderUnknownFileNeedsAcceptUnresolved: with the compaction's
// backup gone and f000.dat's original chunk vacated and deleted, when a
// balance before v0.52.0 moved it can't be told and nothing vouches for it
// (ORDER UNKNOWN), which verify --deep only warns of. Balance --execute
// refuses it until --accept-unresolved, as prune and delete do (#2432), and
// with it moves the files, f000.dat with no origin recorded, so verify
// --deep still reports it.
//
// #2658: as TestBalance_RefusesAMisbalancedVersionUntilRepaired's, the kept
// version lists two files of its own, in one shard (ownPairChain), so a
// balance moves f000.dat.
func TestBalance_AnOrderUnknownFileNeedsAcceptUnresolved(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "balance-unknown-2450"
	_, kept, _ := misbalancedVersion(t, e, prefix, true, func() (map[string]string, []string, string) {
		return ownPairChain(t, e, prefix)
	})
	_, err := e.s3.DeleteObject(context.Background(), &s3.DeleteObjectInput{Bucket: aws.String(e.bucket),
		Key: aws.String(manifest.UploadKey(prefix, kept, manifest.ManifestFileNameGZ) + manifest.CompactionBackupSuffix)})
	require.NoError(t, err)
	url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + kept
	before := objectsUnder2090(t, e.s3, e.bucket, prefix)

	out, err := runOut(t, NewBalanceCmd(), url, "--execute", "--yes", "--region", testRegion)
	require.Error(t, err, out)
	assert.Equal(t, ExitError, ExitCode(err), "%v", err)
	assert.Contains(t, out, "f000.dat ORDER UNKNOWN")
	assert.ErrorContains(t, err, "refusing to balance: version "+kept+" holds 1 file(s) that such a balance moved, "+
		"whose balance can't be ordered against its version's compaction")
	assert.ErrorContains(t, err, "run the balance again with --accept-unresolved")
	assert.Equal(t, before, objectsUnder2090(t, e.s3, e.bucket, prefix), "nothing written or deleted")

	// The review of #2466: a dry run shows its plan and says the run would
	// be refused, exit 1; with --accept-unresolved it warns, as the run
	// would, and exits 0. Neither writes anything.
	out, err = runOut(t, NewBalanceCmd(), url, "--dry-run", "--region", testRegion)
	require.Error(t, err, out)
	assert.Equal(t, ExitError, ExitCode(err), "%v", err)
	assert.Contains(t, out, "f000.dat ORDER UNKNOWN")
	assert.Contains(t, out, "Dry Run Results", "the dry run shows its plan")
	assert.Contains(t, out, "⛔ This balance --execute would be REFUSED: refusing to balance: version "+kept+
		" holds 1 file(s) that such a balance moved")
	out, err = runOut(t, NewBalanceCmd(), url, "--dry-run", "--accept-unresolved", "--region", testRegion)
	require.NoError(t, err, out)
	assert.Contains(t, out, "--accept-unresolved accepts the 1 file(s) of version "+kept+" whose order can't be told")
	assert.Contains(t, out, "Dry Run Results")
	assert.NotContains(t, out, "would be REFUSED")
	assert.Equal(t, before, objectsUnder2090(t, e.s3, e.bucket, prefix), "a dry run writes and deletes nothing")

	out, err = runOut(t, NewBalanceCmd(), url, "--execute", "--yes", "--accept-unresolved", "--region", testRegion)
	require.NoError(t, err, out)
	assert.Contains(t, out, "--accept-unresolved accepts the 1 file(s) of version "+kept+" whose order can't be told")
	assert.Contains(t, out, "Files moved:")
	requireMovedFiles(t, out)
	out, err = runOut(t, NewVerifyCmd(), url, "--deep", "--region", testRegion)
	require.NoError(t, err, out)
	assert.Regexp(t, `order unknown: 1 moved files: [^\n]*f000\.dat`, out, "an accepted file isn't cleared by the balance")
}
