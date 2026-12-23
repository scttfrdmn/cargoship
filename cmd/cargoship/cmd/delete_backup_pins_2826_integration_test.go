//go:build integration

package cmd

import (
	"crypto/rand"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// chain2826 makes a dataset of two versions under prefix, v1 and v2. With
// named, v2 changes one of two files, so a compaction of it names v1's
// chunk; without, it changes the one file there is, so a compaction of it
// names none of v1's objects. It returns v1, v2 and the dataset's ID.
func chain2826(t *testing.T, e *uploadEmulator, prefix string, named bool) (v1, v2, dataset string) {
	t.Helper()
	if named {
		_, ids, dataset := compactionRaceChain(t, e, prefix, 2)
		return ids[0], ids[1], dataset
	}
	body := func(tag string) string {
		b := make([]byte, 16*1024)
		_, err := rand.Read(b)
		require.NoError(t, err)
		return tag + string(b)
	}
	src := writeSourceTree(t, map[string]string{"f000.dat": body("v1")})
	require.NoError(t, e.sync(t, src, prefix, "--shard-count", "4"))
	p := filepath.Join(src, "f000.dat")
	mt := time.Now().Add(10 * time.Minute)
	require.NoError(t, os.WriteFile(p, []byte(body("v2")), 0o600))
	require.NoError(t, os.Chtimes(p, mt, mt))
	require.NoError(t, e.sync(t, src, prefix, "--shard-count", "4"))
	vs := deletionTestVersions(t, e, prefix)
	require.Len(t, vs, 2)
	for _, v := range vs {
		if v.PreviousManifestID == "" {
			v1 = v.UploadID
		} else {
			v2 = v.UploadID
		}
	}
	dataset, err := manifest.DatasetIDOf(t.Context(), vs[0], nil)
	require.NoError(t, err)
	return v1, v2, dataset
}

// interruptPrune2826 runs a prune of dataset under prefix keeping 1 that S3
// stops between storing its compaction of v2 and checking it, so v2 is
// compacted with its .pre-compact.bak beside it, which builds on v1: the
// prune may have been about to undo the compaction. It returns the backup's
// key. The interrupt is off once it returns.
func interruptPrune2826(t *testing.T, e *uploadEmulator, prefix, dataset, v1, v2 string) string {
	t.Helper()
	interrupt := interruptCompaction(v2)
	raceProxy(t, interrupt)
	out, err := e.pruneKeeping(t, prefix, dataset, 1)
	interrupt.off.Store(true)
	require.Error(t, err, out)
	return requireBackup2826(t, e, prefix, v1, v2)
}

// requireBackup2826 requires that v2, under prefix, is compacted with one
// backup beside it, and v1 is still there, and returns the backup's key.
func requireBackup2826(t *testing.T, e *uploadEmulator, prefix, v1, v2 string) string {
	t.Helper()
	baks := e.backups(t, prefix)
	require.Len(t, baks, 1, "the stopped prune leaves v2's backup")
	require.True(t, strings.HasSuffix(baks[0], "/uploads/"+v2+"/manifest.json.gz"+preCompactBackupSuffix), baks[0])
	require.Empty(t, e.manifestOf(t, prefix, v2).PreviousManifestID, "v2 is compacted")
	require.ElementsMatch(t, []string{v1, v2}, versionsUnder(t, e, prefix), "and v1 is still there")
	return baks[0]
}

// interruptedBackup2826 is chain2826 with interruptPrune2826 run on it. It
// returns v1, v2 and the backup's key.
func interruptedBackup2826(t *testing.T, e *uploadEmulator, prefix string, named bool) (v1, v2, bak string) {
	t.Helper()
	v1, v2, dataset := chain2826(t, e, prefix, named)
	return v1, v2, interruptPrune2826(t, e, prefix, dataset, v1, v2)
}

// TestDelete_RefusesAVersionAnUncheckedBackupBuildsOn pins #2826. dataset
// prune keeps a version that an unchecked .pre-compact.bak builds on (#1858):
// the prune that compacted the version may still undo the compaction, and the
// undo chains it to that version again. delete read no backup, so it deleted
// such a version: without a word when the compaction names none of its
// objects, and with --allow-dependents, without naming the backup, when it
// does. The undo then chains the version to a manifest that is gone. Now the
// delete is refused, naming the backup as prune's Keep line does, and
// --allow-dependents deletes it anyway, naming the backup. Once the backup is
// gone, the delete goes on as before.
func TestDelete_RefusesAVersionAnUncheckedBackupBuildsOn(t *testing.T) {
	for _, c := range []struct {
		name  string
		named bool
	}{
		{"a compaction that names none of its objects", false},
		{"a compaction that names its objects", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			prefix := "backup-pins-2826"
			if c.named {
				prefix += "-named"
			}
			v1, v2, bak := interruptedBackup2826(t, e, prefix, c.named)
			url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + v1
			backup := "s3://" + e.bucket + "/" + bak

			out, err := runOut(t, NewDeleteCmd(), url, "--yes", "--region", testRegion)
			require.Error(t, err, out)
			t.Log(out)
			assert.Contains(t, err.Error(), backup, "the refusal names the backup")
			assert.Contains(t, err.Error(), "LastModified")
			assert.Contains(t, err.Error(), v2, "and the version it is the backup of")
			assert.Contains(t, err.Error(), "--allow-dependents")
			assert.ElementsMatch(t, []string{v1, v2}, versionsUnder(t, e, prefix), "nothing is deleted")

			out, err = runOut(t, NewDeleteCmd(), url, "--dry-run", "--region", testRegion)
			assert.Contains(t, out+errText(err), backup, "a dry run names the backup too")

			if !c.named {
				// Once the backup is gone, nothing builds on v1.
				e.removeBackups(t, prefix)
				out, err = runOut(t, NewDeleteCmd(), url, "--yes", "--region", testRegion)
				require.NoError(t, err, out)
				assert.NotContains(t, out, preCompactBackupSuffix)
				assert.Equal(t, []string{v2}, versionsUnder(t, e, prefix))
				return
			}
			// The compaction names f001's chunk, which only v1 stored, so
			// v2 loses f001 with it (--allow-dropping-files).
			out, err = runOut(t, NewDeleteCmd(), url, "--yes", "--allow-dependents", "--allow-dropping-files",
				"--region", testRegion)
			require.NoError(t, err, out)
			assert.Contains(t, out, backup, "--allow-dependents deletes it, naming the backup")
			assert.Equal(t, []string{v2}, versionsUnder(t, e, prefix))
		})
	}
}

// TestDelete_GoesOnWhenTheBackupsCantBeRead pins the coordinator's rule for
// #2826: a backup S3 denies a read of, as for a role without s3:GetObject on
// .pre-compact.bak, one in an archive storage class S3 serves no GET of, and
// one that isn't a manifest, which no undo can use either, are said on
// stderr, and the delete goes on as v0.54.0, which read none, did. A refusal
// there would turn every such delete into a new one, and the stake is an
// undo that then fails loudly, not data. A dry run says the same.
func TestDelete_GoesOnWhenTheBackupsCantBeRead(t *testing.T) {
	isBackup := func(method string) func(*http.Request) bool {
		return func(r *http.Request) bool {
			return r.Method == method && strings.HasSuffix(r.URL.Path, preCompactBackupSuffix)
		}
	}
	for _, c := range []struct {
		name  string
		step  func(e *uploadEmulator, bak string) *raceStep
		cause string
	}{
		{"S3 denying the HEAD", func(*uploadEmulator, string) *raceStep {
			return &raceStep{every: true, status: http.StatusForbidden, match: isBackup(http.MethodHead)}
		}, "403"},
		{"a backup in an archive storage class", func(*uploadEmulator, string) *raceStep {
			return &raceStep{every: true, match: isBackup(http.MethodGet), serve: func(w http.ResponseWriter, _ *http.Request,
				_ http.Handler) {
				w.Header().Set("Content-Type", "application/xml")
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><Error><Code>InvalidObjectState</Code>` +
					`<Message>cargoship-test archived</Message></Error>`))
			}}
		}, "InvalidObjectState"},
		{"a backup that isn't a manifest", func(e *uploadEmulator, bak string) *raceStep {
			e.putObject(t, bak, "cargoship-test 2826 not a manifest")
			return &raceStep{match: func(*http.Request) bool { return false }}
		}, "isn't a manifest prune can read"},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			const prefix = "backup-pins-2826-unread"
			v1, v2, bak := interruptedBackup2826(t, e, prefix, false)
			raceProxy(t, c.step(e, bak))
			url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + v1
			const warned = "Warning: delete: the backups a prune leaves beside the versions of upload "

			out, err := runOut(t, NewDeleteCmd(), url, "--dry-run", "--region", testRegion)
			require.NoError(t, err, out)
			assert.Contains(t, out, warned+v1+"'s dataset", "a dry run says so")
			assert.Contains(t, out, "couldn't be read")
			assert.Contains(t, out, c.cause)
			assert.Contains(t, out, "so the delete goes on as v0.54.0, which read none, did")

			out, err = runOut(t, NewDeleteCmd(), url, "--yes", "--region", testRegion)
			require.NoError(t, err, out)
			t.Log(out)
			assert.Contains(t, out, warned+v1+"'s dataset")
			assert.Equal(t, 1, strings.Count(out, warned), "said once")
			assert.Equal(t, []string{v2}, versionsUnder(t, e, prefix), "and it goes on")
		})
	}
}

// TestDelete_FailsWhenS3FailsTheBackupsRead pins the #2839 review, finding
// 1: a read of the backups that S3 fails, as it does when it throttles or
// errs, or that times out, is the delete's error, not a warning. It warned
// and went on, so a 503 deleted the version a backup builds on. It now
// exits 1, deletes nothing, and names what failed.
func TestDelete_FailsWhenS3FailsTheBackupsRead(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "backup-pins-2826-failed"
	v1, v2, bak := interruptedBackup2826(t, e, prefix, false)
	raceProxy(t, &raceStep{every: true, status: http.StatusServiceUnavailable, match: func(r *http.Request) bool {
		return r.Method == http.MethodHead && strings.HasSuffix(r.URL.Path, preCompactBackupSuffix)
	}})
	url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + v1

	out, err := runOut(t, NewDeleteCmd(), url, "--yes", "--region", testRegion)
	require.Error(t, err, out)
	t.Log(err)
	assert.Equal(t, ExitError, ExitCode(err))
	assert.Contains(t, err.Error(), "unable to read the backups")
	assert.Contains(t, err.Error(), "so nothing was deleted")
	assert.Contains(t, err.Error(), strings.TrimSuffix(bak, "manifest.json.gz"+preCompactBackupSuffix), "it names the backup it couldn't read")
	assert.NotContains(t, out, "Warning: delete: the backups", "and doesn't warn and go on")
	assert.ElementsMatch(t, []string{v1, v2}, versionsUnder(t, e, prefix), "nothing is deleted")
}

// TestDelete_RefusesAVersionABackupOfALegacyChainBuildsOn pins the #2839
// review, finding 2: a version that records no dataset ID, as one a release
// before #521 stored, is of the dataset of the version at its chain's root,
// which a self-contained one is of its own. So delete took a compacted v2
// that records none as another dataset than v1's, read no backup beside it,
// and deleted v1, which v2's backup builds on. A version is left out only
// when it and the target each record a dataset ID, and those differ.
func TestDelete_RefusesAVersionABackupOfALegacyChainBuildsOn(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "backup-pins-2826-legacy"
	v1, v2, bak := interruptedBackup2826(t, e, prefix, false)
	for _, id := range []string{v1, v2} {
		m := e.manifestOf(t, prefix, id)
		m.DatasetID = ""
		require.NoError(t, m.UploadToS3(t.Context(), e.s3, true))
		require.Empty(t, e.manifestOf(t, prefix, id).DatasetID, "%s records no dataset ID", id)
	}
	url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + v1

	out, err := runOut(t, NewDeleteCmd(), url, "--yes", "--region", testRegion)
	require.Error(t, err, out)
	assert.Contains(t, err.Error(), "s3://"+e.bucket+"/"+bak, "the refusal names the backup")
	assert.ElementsMatch(t, []string{v1, v2}, versionsUnder(t, e, prefix), "nothing is deleted")
}

// TestDelete_SaysABackupTheReCheckFinds pins the #2839 review, finding 3: a
// backup the check just before the deletes finds, as a prune that compacted
// a version while the delete waited left, is named with --allow-dependents
// too. The re-check showed its pin only with its refusal, so with the flag
// the delete went on without naming it. A prune, stopped between storing
// its compaction of v2 and checking it, runs once the delete has read the
// backups, before the re-check.
func TestDelete_SaysABackupTheReCheckFinds(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "backup-pins-2826-recheck"
	v1, v2, dataset := chain2826(t, e, prefix, true)
	interrupt := interruptCompaction(v2)
	var nested atomic.Bool
	gate := interrupt.match
	interrupt.match = func(r *http.Request) bool { return nested.Load() && gate(r) }
	var pruneOut string
	var pruneErr error
	raceProxy(t, interrupt, &raceStep{match: isListOf(prefix + "/uploads/" + v1 + "/"), after: true, run: func(*http.Request) {
		nested.Store(true)
		defer nested.Store(false)
		pruneOut, pruneErr = e.pruneKeeping(t, prefix, dataset, 1)
		interrupt.off.Store(true)
	}})
	url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + v1

	out, err := runOut(t, NewDeleteCmd(), url, "--yes", "--allow-dependents", "--allow-dropping-files", "--region", testRegion)
	require.Error(t, pruneErr, pruneOut)
	require.NoError(t, err, out)
	t.Log(out)
	bak := "manifest.json.gz" + preCompactBackupSuffix
	first := strings.Index(out, "--allow-dependents set: proceeding anyway — the dependent uploads above")
	require.GreaterOrEqual(t, first, 0, out)
	assert.NotContains(t, out[:first], bak, "the first check found no backup")
	assert.Contains(t, out, "s3://"+e.bucket+"/"+prefix+"/uploads/"+v2+"/"+bak, "the re-check names the backup")
	assert.Contains(t, out, "an undo of that compaction WILL chain version "+v2)
	assert.Equal(t, []string{v2}, versionsUnder(t, e, prefix))
}

// errText is err's text, or "" for nil.
func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
