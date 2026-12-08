//go:build integration

package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"path"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// misbalancedVersion is a dataset of two versions under prefix, from chain
// (compactionRaceChain or legacyChain), whose second, kept, a prune
// compacted and a balance of a release from v0.31.0 to v0.51.1 then moved
// f000.dat of (oldBalance): it read the first version's bytes, from the
// first version's chunk of the same ID (#1930). want is what kept holds,
// and rKey the rebalance chunk f000.dat's entry names, as recorded. With
// vacate, the balance vacated f000.dat's own chunk, and deleted it.
func misbalancedVersion(t *testing.T, e *uploadEmulator, prefix string, vacate bool,
	chain func() (map[string]string, []string, string)) (want map[string]string, kept, rKey string) {
	t.Helper()
	want, ids, dataset := chain()
	v1, kept := e.manifestOf(t, prefix, ids[0]), ids[1]
	v1Key, p, _ := e.fileChunk(t, v1, "f000.dat")
	_, v1Data := e.chunkMembers(t, v1Key)
	require.NotEmpty(t, v1Data[p], "v1's chunk holds f000.dat")
	out, err := e.pruneKeeping(t, prefix, dataset, 1)
	require.NoError(t, err, out)
	require.Contains(t, out, "Compacted upload "+kept)
	return want, kept, e.oldBalance(t, prefix, kept, v1Data[p], vacate)
}

// manifestBody is the stored body of upload id's manifest under prefix.
func (e *uploadEmulator) manifestBody(t *testing.T, prefix, id string) []byte {
	t.Helper()
	return e.object(t, manifest.UploadKey(prefix, id, manifest.ManifestFileNameGZ))
}

// repairVia runs balance --repair on the upload at prefix and id, as
// balanceVia runs balance --execute, with rt the transport of its every
// request, and returns what it printed and its error.
func (e *uploadEmulator) repairVia(prefix, id string, rt http.RoundTripper, opt balanceRepairOptions) (string, error) {
	ctx := context.Background()
	client := s3.New(e.s3.Options(), func(o *s3.Options) { o.HTTPClient = &http.Client{Transport: rt} })
	m, src, err := readBalanceManifest(ctx, client, e.kms, e.bucket, prefix, id)
	if err != nil {
		return "", err
	}
	var out strings.Builder
	c := &cobra.Command{}
	c.SetOut(&out)
	c.SetErr(&out)
	err = runBalanceRepair(ctx, c, m, src, client, e.kms, e.bucket, prefix, opt)
	return out.String(), err
}

// TestBalanceRepair_PointsAMisbalancedFileBackAtItsOriginalChunk pins
// #1940's repair, PR 4 of its design. A balance of a release from v0.31.0
// to v0.51.1 of a version prune compacted stored another version's bytes
// as f000.dat (#1930), which verify --deep reports MISBALANCED. balance
// --repair is a dry run that exits 1 and stores nothing; with --execute it
// points f000.dat back at its original chunk, a framed one, at its offset
// there, and marks the version checked, so verify --deep passes and restore
// restores f000.dat's own bytes. The rebalance chunk stays listed and
// stored, for prune and delete to reclaim, and a second run changes
// nothing.
func TestBalanceRepair_PointsAMisbalancedFileBackAtItsOriginalChunk(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "balance-repair-1940"
	want, kept, rKey := misbalancedVersion(t, e, prefix, false, func() (map[string]string, []string, string) {
		return compactionRaceChain(t, e, prefix, 2, "--no-file-checksums")
	})
	url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + kept
	damaged := e.manifestBody(t, prefix, kept)
	m := e.manifestOf(t, prefix, kept)
	var frames bool
	for _, c := range m.Chunks {
		frames = frames || len(c.Frames) > 0
	}
	require.True(t, frames, "the original chunk has a frame index, so its offset is checked")

	out, err := runOut(t, NewBalanceCmd(), url, "--repair", "--region", testRegion)
	require.Error(t, err, out)
	assert.Equal(t, 1, ExitCode(err))
	assert.Contains(t, out, "f000.dat MISBALANCED: it holds another version's bytes")
	assert.Contains(t, out, "--execute points it back at")
	assert.Contains(t, out, "🔍 Dry run: nothing is stored. With --execute, balance --repair repairs 1 file(s), and marks "+kept+" checked")
	assert.Equal(t, damaged, e.manifestBody(t, prefix, kept), "a dry run stores nothing")

	out, err = runOut(t, NewBalanceCmd(), url, "--repair", "--execute", "--region", testRegion)
	require.NoError(t, err, out)
	assert.Contains(t, out, "f000.dat REPAIRED: points back at ")
	assert.Contains(t, out, "✅ Repaired 1 file(s) of "+kept+", and marked "+kept+" checked")
	m = e.manifestOf(t, prefix, kept)
	require.NotNil(t, m.RebalanceCheck, "the version is marked checked")
	assert.Empty(t, m.RebalanceCheck.Unresolved)
	_, _, fi := e.fileChunk(t, m, "f000.dat")
	assert.False(t, manifest.IsRebalanceChunkKey(m.Prefix, m.Bucket, m.Files[fi].S3Key), "f000.dat names its original chunk")
	listed := false
	for _, c := range m.Chunks {
		listed = listed || c.S3Key == rKey
	}
	assert.True(t, listed, "the rebalance chunk stays listed, for prune and delete to reclaim")
	e.object(t, manifest.ResolveObjectKey(m.Prefix, m.Bucket, rKey))

	out, err = runOut(t, NewVerifyCmd(), url, "--deep", "--region", testRegion)
	require.NoError(t, err, out)
	assert.NotContains(t, out, "MISBALANCED")
	restoresAll(t, url, want)

	repaired := e.manifestBody(t, prefix, kept)
	out, err = runOut(t, NewBalanceCmd(), url, "--repair", "--execute", "--region", testRegion)
	require.NoError(t, err, out)
	assert.Contains(t, out, kept+" was checked for the files a balance before v0.52.0 moved by v")
	assert.NotContains(t, out, "Storing the repaired manifest")
	assert.Equal(t, repaired, e.manifestBody(t, prefix, kept), "a second run changes nothing")
}

// TestBalanceRepair_ReportsJSON: --format json is --repair's report, a dry
// run or not, alone on stdout.
func TestBalanceRepair_ReportsJSON(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "balance-repair-json-1940"
	_, kept, rKey := misbalancedVersion(t, e, prefix, false, func() (map[string]string, []string, string) {
		return compactionRaceChain(t, e, prefix, 2, "--no-file-checksums")
	})
	url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + kept

	c := NewBalanceCmd()
	var stdout, stderr bytes.Buffer
	c.SetArgs([]string{url, "--repair", "--format", "json", "--region", testRegion})
	c.SetOut(&stdout)
	c.SetErr(&stderr)
	c.SilenceUsage, c.SilenceErrors = true, true
	var err error
	printed := captureStdout(t, func() { err = c.Execute() })
	require.Error(t, err, stderr.String())
	assert.Equal(t, 1, ExitCode(err))
	assert.NotContains(t, printed, "{", "the progress lines go to stderr")

	var report struct {
		UploadID string `json:"upload_id"`
		DryRun   bool   `json:"dry_run"`
		Stored   bool   `json:"stored"`
		Marked   bool   `json:"marked"`
		Repaired []struct {
			Path, Key, Original string
		} `json:"repaired"`
	}
	require.NoError(t, json.Unmarshal(stdout.Bytes(), &report), "stdout is the JSON report alone:\n%s", stdout.String())
	assert.Equal(t, kept, report.UploadID)
	assert.True(t, report.DryRun)
	assert.False(t, report.Stored)
	assert.True(t, report.Marked, "a dry run reports the mark --execute stores")
	require.Len(t, report.Repaired, 1)
	assert.Equal(t, "f000.dat", path.Base(report.Repaired[0].Path))
	assert.Equal(t, rKey, report.Repaired[0].Key)
	assert.NotEmpty(t, report.Repaired[0].Original)
}

// TestBalanceRepair_AnUnresolvedFileIsAcceptedOnlyWhenAsked: with its
// original chunk vacated and deleted, f000.dat can be neither vouched for
// nor repaired (UNRESOLVED). --execute leaves the version unmarked and
// exits 1; --accept-unresolved marks it checked with f000.dat recorded as
// unresolved, exit 0.
func TestBalanceRepair_AnUnresolvedFileIsAcceptedOnlyWhenAsked(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "balance-repair-unresolved-1940"
	_, kept, _ := misbalancedVersion(t, e, prefix, true, func() (map[string]string, []string, string) {
		return compactionRaceChain(t, e, prefix, 2, "--no-file-checksums")
	})
	url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + kept
	damaged := e.manifestBody(t, prefix, kept)

	out, err := runOut(t, NewBalanceCmd(), url, "--repair", "--execute", "--region", testRegion)
	require.Error(t, err, out)
	assert.Equal(t, 1, ExitCode(err))
	assert.Contains(t, out, "f000.dat UNRESOLVED: no per-file checksum, and no stored chunk of the manifest holds it")
	assert.Contains(t, out, "⚠️  Nothing to repair in "+kept+", and "+kept+" isn't marked checked: 1 moved file(s)")
	assert.Contains(t, out, "--accept-unresolved marks it checked")
	assert.Contains(t, out, "`cargoship sync --force` stores a full version with their own bytes")
	assert.Equal(t, damaged, e.manifestBody(t, prefix, kept), "nothing to store")

	out, err = runOut(t, NewBalanceCmd(), url, "--repair", "--execute", "--accept-unresolved", "--region", testRegion)
	require.NoError(t, err, out)
	m := e.manifestOf(t, prefix, kept)
	require.NotNil(t, m.RebalanceCheck)
	_, p, _ := e.fileChunk(t, m, "f000.dat")
	assert.Equal(t, []string{p}, m.RebalanceCheck.Unresolved)
	assert.Contains(t, out, "marked "+kept+" checked, so it isn't checked again, with 1 file(s) recorded as unresolved")
}

// TestBalanceRepair_AnOrderUnknownFileIsAWarning: with the compaction's
// backup gone and f000.dat's original chunk vacated and deleted, when it was
// balanced can't be told and nothing vouches for it (ORDER UNKNOWN). That is
// a warning, as in verify --deep: --execute stores nothing and exits 0, and
// the version stays unmarked until --accept-unresolved marks it.
func TestBalanceRepair_AnOrderUnknownFileIsAWarning(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "balance-repair-unknown-1940"
	_, kept, _ := misbalancedVersion(t, e, prefix, true, func() (map[string]string, []string, string) {
		return compactionRaceChain(t, e, prefix, 2, "--no-file-checksums")
	})
	_, err := e.s3.DeleteObject(context.Background(), &s3.DeleteObjectInput{Bucket: aws.String(e.bucket),
		Key: aws.String(manifest.UploadKey(prefix, kept, manifest.ManifestFileNameGZ) + manifest.CompactionBackupSuffix)})
	require.NoError(t, err)
	url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + kept
	damaged := e.manifestBody(t, prefix, kept)

	for _, args := range [][]string{{"--repair"}, {"--repair", "--execute"}} {
		out, err := runOut(t, NewBalanceCmd(), append([]string{url, "--region", testRegion}, args...)...)
		require.NoError(t, err, "%v: an order unknown is a warning\n%s", args, out)
		assert.Contains(t, out, "f000.dat ORDER UNKNOWN")
		assert.NotContains(t, out, "MISBALANCED")
		assert.Equal(t, damaged, e.manifestBody(t, prefix, kept), "%v: nothing is stored", args)
	}

	out, err := runOut(t, NewBalanceCmd(), url, "--repair", "--execute", "--accept-unresolved", "--region", testRegion)
	require.NoError(t, err, out)
	m := e.manifestOf(t, prefix, kept)
	require.NotNil(t, m.RebalanceCheck, out)
	_, p, _ := e.fileChunk(t, m, "f000.dat")
	assert.Equal(t, []string{p}, m.RebalanceCheck.Unresolved)
}

// TestBalanceRepair_AManifestChangedMeanwhileKeepsTheOtherWrite: another
// command stored the manifest after balance --repair read it: the repair's
// conditional write fails (412), nothing of it is stored, and it exits 1,
// saying to run it again.
func TestBalanceRepair_AManifestChangedMeanwhileKeepsTheOtherWrite(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "balance-repair-412-1940"
	_, kept, rKey := misbalancedVersion(t, e, prefix, false, func() (map[string]string, []string, string) {
		return compactionRaceChain(t, e, prefix, 2, "--no-file-checksums")
	})
	other := e.manifestOf(t, prefix, kept)
	other.Hostname = "another writer's"
	var wrote atomic.Bool
	var werr error
	hook := &hookTransport{before: func(r *http.Request) {
		if isManifestWrite(kept)(r) && wrote.CompareAndSwap(false, true) {
			werr = other.UploadToS3(context.Background(), e.s3, true)
		}
	}}

	out, err := e.repairVia(prefix, kept, hook, balanceRepairOptions{execute: true})
	require.True(t, wrote.Load(), "the repair reached its write: %v\n%s", err, out)
	require.NoError(t, werr)
	require.Error(t, err, out)
	assert.ErrorIs(t, err, manifest.ErrManifestChanged)
	assert.Contains(t, err.Error(), "changed the manifest of "+kept+" since balance --repair read it, so the repair isn't stored")
	assert.Contains(t, out, "the repair, which isn't stored, points it back at")
	m := e.manifestOf(t, prefix, kept)
	assert.Equal(t, "another writer's", m.Hostname, "the other write stands")
	assert.Nil(t, m.RebalanceCheck)
	_, _, fi := e.fileChunk(t, m, "f000.dat")
	assert.Equal(t, rKey, m.Files[fi].S3Key)
}

// TestBalanceRepair_RemovesAPre1012Copy: a version a release before v0.44.0
// stored at "<prefix>//uploads/" (#1012), with its files' checksums, still
// has the manifest an old balance replaced at the legacy key. balance
// --repair --execute finds f000.dat's original by its checksum, stores the
// repair, removes the legacy copy, which names the rebalance chunk, as
// balance --execute does (#1171), and its manifest stands and restores.
func TestBalanceRepair_RemovesAPre1012Copy(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "balance-repair-legacy-1940"
	want, kept, rKey := misbalancedVersion(t, e, prefix, false, func() (map[string]string, []string, string) {
		return legacyChain(t, e, prefix, 2)
	})
	url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + kept
	damaged := e.manifestBody(t, prefix, kept)
	legacy := prefix + "//uploads/" + kept + "/" + manifest.ManifestFileNameGZ
	_, err := e.s3.PutObject(context.Background(), &s3.PutObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(legacy),
		Body: bytes.NewReader(damaged)})
	require.NoError(t, err)
	m := e.manifestOf(t, prefix, kept)
	_, _, fi := e.fileChunk(t, m, "f000.dat")
	require.NotEmpty(t, m.Files[fi].Checksum, "the files record their checksums")

	out, err := runOut(t, NewBalanceCmd(), url, "--repair", "--execute", "--region", testRegion)
	require.NoError(t, err, out)
	assert.Contains(t, out, "f000.dat REPAIRED: points back at ")
	assert.Contains(t, out, "Removed the pre-#1012 manifest s3://"+e.bucket+"/"+legacy)
	m = e.manifestOf(t, prefix, kept)
	require.NotNil(t, m.RebalanceCheck)
	_, _, fi = e.fileChunk(t, m, "f000.dat")
	assert.NotEqual(t, rKey, m.Files[fi].S3Key)
	out, err = runOut(t, NewVerifyCmd(), url, "--deep", "--region", testRegion)
	require.NoError(t, err, out)
	restoresAll(t, url, want)
}

// TestBalanceRepair_RefusesFlagsItDoesntUse: --repair writes no chunk and
// deletes none, so --threshold, --tag-chunks and --yes are usage errors with
// it, and --accept-unresolved is one without it (exit 2).
func TestBalanceRepair_RefusesFlagsItDoesntUse(t *testing.T) {
	const url = "s3://b/p/uploads/20261201-a1b2c3d4"
	for _, args := range [][]string{
		{"--accept-unresolved"},
		{"--accept-unresolved", "--execute"},
		{"--repair", "--threshold", "3"},
		{"--repair", "--tag-chunks"},
		{"--repair", "--execute", "--yes"},
	} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			out, err := runOut(t, NewBalanceCmd(), append([]string{url, "--region", testRegion}, args...)...)
			require.Error(t, err, out)
			assert.Equal(t, 2, ExitCode(err), "%v", err)
		})
	}
}
