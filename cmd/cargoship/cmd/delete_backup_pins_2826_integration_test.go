//go:build integration

package cmd

import (
	"crypto/rand"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// interruptedBackup2826 makes a dataset of two versions under prefix, v1 and
// v2, and stops a prune between storing its compaction of v2 and checking it,
// so v2 is compacted with its .pre-compact.bak beside it, which builds on v1:
// the prune may have been about to undo the compaction. With named, v2
// changes one of two files, so the compaction names v1's chunk; without, it
// changes the one file there is, so the compaction names none of v1's
// objects. It returns v1, v2 and the backup's key.
func interruptedBackup2826(t *testing.T, e *uploadEmulator, prefix string, named bool) (v1, v2, bak string) {
	t.Helper()
	var ids []string
	var dataset string
	if named {
		_, ids, dataset = compactionRaceChain(t, e, prefix, 2)
	} else {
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
				ids = append([]string{v.UploadID}, ids...)
			} else {
				ids = append(ids, v.UploadID)
			}
		}
		var err error
		dataset, err = manifest.DatasetIDOf(t.Context(), vs[0], nil)
		require.NoError(t, err)
	}
	v1, v2 = ids[0], ids[1]
	interrupt := interruptCompaction(v2)
	raceProxy(t, interrupt)
	out, err := e.pruneKeeping(t, prefix, dataset, 1)
	interrupt.off.Store(true)
	require.Error(t, err, out)
	baks := e.backups(t, prefix)
	require.Len(t, baks, 1, "the stopped prune leaves v2's backup")
	require.True(t, strings.HasSuffix(baks[0], "/uploads/"+v2+"/manifest.json.gz"+preCompactBackupSuffix), baks[0])
	require.Empty(t, e.manifestOf(t, prefix, v2).PreviousManifestID, "v2 is compacted")
	require.ElementsMatch(t, []string{v1, v2}, versionsUnder(t, e, prefix), "and v1 is still there")
	return v1, v2, baks[0]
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
// #2826: a backup S3 refuses a read of, as for a role without s3:GetObject on
// .pre-compact.bak, or one in an archive storage class, is said on stderr,
// and the delete goes on as v0.54.0, which read none, did. A refusal there
// would turn every such delete into a new one, and the stake is an undo that
// then fails loudly, not data. A dry run says the same.
func TestDelete_GoesOnWhenTheBackupsCantBeRead(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "backup-pins-2826-unread"
	v1, v2, _ := interruptedBackup2826(t, e, prefix, false)
	raceProxy(t, &raceStep{every: true, status: http.StatusForbidden, match: func(r *http.Request) bool {
		return r.Method == http.MethodHead && strings.HasSuffix(r.URL.Path, preCompactBackupSuffix)
	}})
	url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + v1
	const warned = "Warning: delete: the backups a prune leaves beside the versions of upload "

	out, err := runOut(t, NewDeleteCmd(), url, "--dry-run", "--region", testRegion)
	require.NoError(t, err, out)
	assert.Contains(t, out, warned+v1+"'s dataset", "a dry run says so")
	assert.Contains(t, out, "couldn't be read")
	assert.Contains(t, out, "so the delete goes on as v0.54.0, which read none, did")

	out, err = runOut(t, NewDeleteCmd(), url, "--yes", "--region", testRegion)
	require.NoError(t, err, out)
	t.Log(out)
	assert.Contains(t, out, warned+v1+"'s dataset")
	assert.Equal(t, 1, strings.Count(out, warned), "said once")
	assert.Equal(t, []string{v2}, versionsUnder(t, e, prefix), "and it goes on")
}

// errText is err's text, or "" for nil.
func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
