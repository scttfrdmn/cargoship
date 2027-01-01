//go:build integration

package cmd

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"path"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// legacyChain syncs n versions under prefix, as compactionRaceChain does, and
// moves them where a release before v0.44.0, given the prefix with a
// trailing slash, stored them (#1012): every object under
// "<prefix>/uploads/" to "<prefix>//uploads/", each manifest recording the
// prefix as "<prefix>/".
func legacyChain(t *testing.T, e *uploadEmulator, prefix string, n int) (want map[string]string, ids []string, dataset string) {
	t.Helper()
	return legacyChangingChain(t, e, prefix, n, 1)
}

// legacyChangingChain is legacyChain of changingChain's versions, whose later
// versions each change changed files.
func legacyChangingChain(t *testing.T, e *uploadEmulator, prefix string, n, changed int) (want map[string]string, ids []string, dataset string) {
	t.Helper()
	sizes := make([]int, changed+1)
	for i := range sizes {
		sizes[i] = 16 * 1024
	}
	return legacySizedChain(t, e, prefix, n, sizes)
}

// legacySizedChain is legacyChain of sizedChain's versions.
func legacySizedChain(t *testing.T, e *uploadEmulator, prefix string, n int, sizes []int) (want map[string]string, ids []string, dataset string) {
	t.Helper()
	want, ids, dataset = sizedChain(t, e, prefix, n, sizes)
	ctx := context.Background()
	from, to := prefix+"/uploads/", prefix+"//uploads/"
	for _, key := range e.keys(t, prefix) {
		rest, ok := strings.CutPrefix(key, from)
		if !ok {
			continue
		}
		out, err := e.s3.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(key)})
		require.NoError(t, err)
		data, err := io.ReadAll(out.Body)
		_ = out.Body.Close()
		require.NoError(t, err)
		if path.Base(rest) == manifest.ManifestFileNameGZ {
			m, err := manifest.FromJSONCompressed(data)
			require.NoError(t, err)
			m.Prefix = prefix + "/"
			for i := range m.Shards {
				m.Shards[i].Prefix = fmt.Sprintf("%s//uploads/%s/shard-%d", prefix, m.UploadID, m.Shards[i].ID)
			}
			data, err = m.ToJSONCompressed()
			require.NoError(t, err)
		}
		// Delete before the put: the emulator stores "p//k" and "p/k" in one
		// body file, so deleting the original after the put would empty the
		// moved object.
		_, err = e.s3.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(key)})
		require.NoError(t, err)
		_, err = e.s3.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(to + rest),
			Body: bytes.NewReader(data)})
		require.NoError(t, err)
	}
	for _, k := range e.keys(t, prefix) {
		require.True(t, strings.HasPrefix(k, to), "%s is left at the normalized location", k)
	}
	return want, ids, dataset
}

// manifestObjectsOf returns, sorted, the manifest objects of upload id under
// prefix, at either location, and the backups beside them.
func (e *uploadEmulator) manifestObjectsOf(t *testing.T, prefix, id string) []string {
	t.Helper()
	var out []string
	for _, k := range e.keys(t, prefix) {
		if strings.Contains(k, "/uploads/"+id+"/manifest") {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

// anyVersionsUnder returns the upload IDs under prefix with a final
// manifest at either location, sorted.
func anyVersionsUnder(t *testing.T, e *uploadEmulator, prefix string) []string {
	t.Helper()
	seen := map[string]bool{}
	for _, k := range e.keys(t, prefix) {
		for _, base := range manifest.UploadsPrefixes(prefix) {
			if id, name, ok := manifest.UploadIDFromKey(base, k); ok && isFinalManifestName(name) {
				seen[id] = true
			}
		}
	}
	ids := make([]string, 0, len(seen))
	for id := range seen {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

// backupHead reads the HEAD of the backup at key.
func (e *uploadEmulator) backupHead(t *testing.T, key string) *s3.HeadObjectOutput {
	t.Helper()
	head, err := e.s3.HeadObject(context.Background(), &s3.HeadObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(key)})
	require.NoError(t, err)
	return head
}

// requireBackupPending fails t unless the one backup under prefix is there
// and doesn't record that its compaction is checked, and returns its key.
func (e *uploadEmulator) requireBackupPending(t *testing.T, prefix string) string {
	t.Helper()
	bak := e.backups(t, prefix)
	require.Len(t, bak, 1, "the backup is kept")
	assert.NotEqual(t, compactionChecked, e.backupHead(t, bak[0]).Metadata[compactionMetaKey],
		"and doesn't record that its compaction is checked: it is the version as it was, and another prune keeps "+
			"the versions it builds on")
	return bak[0]
}

// pruneSplit runs dataset prune as pruneKeeping does, with what it prints on
// stdout and on stderr apart.
func (e *uploadEmulator) pruneSplit(t *testing.T, prefix, dataset string, keep int, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	var out, errOut bytes.Buffer
	c := NewDatasetCmd()
	c.SetArgs(append([]string{"prune", "s3://" + e.bucket + "/" + prefix, "--dataset-id", dataset,
		"--keep-last", fmt.Sprint(keep), "--force", "--region", testRegion}, args...))
	c.SetOut(&out)
	c.SetErr(&errOut)
	c.SilenceUsage = true
	c.SilenceErrors = true
	err = c.Execute()
	return out.String(), errOut.String(), err
}

// compactAndStopKeeping is compactAndStop for a prune that keeps keep
// versions.
func (e *uploadEmulator) compactAndStopKeeping(t *testing.T, prefix, dataset, kept string, keep int) {
	t.Helper()
	stop := &raceStep{every: true, status: http.StatusForbidden, match: listOnceCompacted(prefix+"/uploads/"+kept+"/", kept)}
	raceProxy(t, stop)
	out, err := e.pruneKeeping(t, prefix, dataset, keep)
	stop.off.Store(true)
	require.Error(t, err, out)
	require.Empty(t, e.manifestOf(t, prefix, kept).PreviousManifestID, "the prune compacted %s", kept)
	e.removeBackups(t, prefix)
}

// isBackupRead picks a HEAD or a GET of upload id's .pre-compact.bak, at
// either location.
func isBackupRead(id string) func(*http.Request) bool {
	return func(r *http.Request) bool {
		return (r.Method == http.MethodHead || r.Method == http.MethodGet) &&
			strings.HasSuffix(r.URL.Path, "/uploads/"+id+"/"+manifest.ManifestFileNameGZ+preCompactBackupSuffix)
	}
}

// putBackup stores body as a .pre-compact.bak beside upload id's manifest
// under prefix, in storage class class ("" for the default), recording
// metadata.
func (e *uploadEmulator) putBackup(t *testing.T, prefix, id string, body []byte, class types.StorageClass,
	metadata map[string]string) string {
	t.Helper()
	key := manifest.UploadKey(prefix, id, manifest.ManifestFileNameGZ) + preCompactBackupSuffix
	_, err := e.s3.PutObject(context.Background(), &s3.PutObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(key),
		Body: bytes.NewReader(body), StorageClass: class, Metadata: metadata})
	require.NoError(t, err)
	return key
}

// TestPrune_ALegacyDatasetPrunes pins the #1858 review round 4's I1 and,
// as round 5 decided, its constraint on the manifests. A compaction of a
// version a release before v0.44.0 stored under "<prefix>//uploads/" wrote
// the compacted manifest at "<prefix>/uploads/", beside none of the
// version's objects, with the prefix normalized; the check of the kept
// versions' objects then listed the legacy root only for a version that
// records the prefix with its trailing slash, found the version's own chunks
// missing, and refused every prune, saying a restore couldn't bring them
// back. The version also had two manifests, the original beside its backup
// and the compacted one apart. The check lists an upload's legacy root when
// an object isn't found under the other, and the compaction is stored at
// the normalized key, beside its backup, with the legacy original removed,
// as a balance stores its manifest (#1171): every rewriter of the manifest
// writes the one key.
func TestPrune_ALegacyDatasetPrunes(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "legacy-prune"
	want, ids, dataset := legacyChain(t, e, prefix, 3)
	legacy := func(id string) string { return prefix + "//uploads/" + id + "/" + manifest.ManifestFileNameGZ }
	normalized := func(id string) string { return manifest.UploadKey(prefix, id, manifest.ManifestFileNameGZ) }

	out, err := e.pruneKeeping(t, prefix, dataset, 2)
	require.NoError(t, err, out)
	assert.Contains(t, out, "Pruned 1 version(s)")
	require.ElementsMatch(t, ids[1:], anyVersionsUnder(t, e, prefix))
	assert.Equal(t, []string{normalized(ids[1]), normalized(ids[1]) + preCompactBackupSuffix},
		e.manifestObjectsOf(t, prefix, ids[1]),
		"the compacted version has one manifest, at the normalized key, with its backup beside it")
	assert.Equal(t, []string{legacy(ids[2])}, e.manifestObjectsOf(t, prefix, ids[2]), "v3 isn't rewritten")
	assert.Empty(t, e.manifestOf(t, prefix, ids[1]).PreviousManifestID, "it is compacted")
	assert.Equal(t, compactionChecked, e.backupHead(t, normalized(ids[1])+preCompactBackupSuffix).Metadata[compactionMetaKey])
	restoresAll(t, "s3://"+e.bucket+"/"+prefix+"/uploads/"+ids[2], want)

	out, err = e.pruneKeeping(t, prefix, dataset, 2)
	require.NoError(t, err, "run again, it finds the compacted version's objects:\n%s", out)
	assert.Contains(t, out, "Nothing to prune")

	out, err = e.pruneKeeping(t, prefix, dataset, 1)
	require.NoError(t, err, "a compacted legacy version is pruned like any other:\n%s", out)
	assert.Contains(t, out, "Pruned 1 version(s)")
	require.ElementsMatch(t, ids[2:], anyVersionsUnder(t, e, prefix))
	assert.Equal(t, []string{normalized(ids[2]), normalized(ids[2]) + preCompactBackupSuffix},
		e.manifestObjectsOf(t, prefix, ids[2]))
	restoresAll(t, "s3://"+e.bucket+"/"+prefix+"/uploads/"+ids[2], want)
}

// TestPrune_TheGuardListsALegacyRootForAMissOnly pins the cost and the
// failure of the legacy LIST I1's fix adds: none for a version whose objects
// are all found at their keys, one under the upload's legacy root for one
// that isn't, which fails closed when S3 refuses it, and an object at
// neither key still stops the prune.
func TestPrune_TheGuardListsALegacyRootForAMissOnly(t *testing.T) {
	t.Run("a refused legacy LIST deletes nothing", func(t *testing.T) {
		e := newUploadEmulator(t)
		const prefix = "legacy-list-fails"
		_, ids, dataset := legacyChain(t, e, prefix, 2)
		stop := &raceStep{every: true, status: http.StatusForbidden, match: isListOf(prefix + "//uploads/" + ids[1] + "/")}
		raceProxy(t, stop)

		out, err := e.pruneKeeping(t, prefix, dataset, 1)
		stop.off.Store(true)
		require.Error(t, err, out)
		assert.Equal(t, ExitError, ExitCode(err), "%v", err)
		assert.Contains(t, err.Error(), "whether every object the kept versions name is stored can't be told")
		require.Contains(t, anyVersionsUnder(t, e, prefix), ids[0])
	})
	t.Run("an object at neither key stops the prune", func(t *testing.T) {
		e := newUploadEmulator(t)
		const prefix = "legacy-missing"
		_, ids, dataset := legacyChain(t, e, prefix, 3)
		var missing string
		for _, k := range e.keys(t, prefix) {
			if strings.HasPrefix(k, prefix+"//uploads/"+ids[2]+"/") && strings.Contains(k, "/chunk-") {
				missing = k
			}
		}
		require.NotEmpty(t, missing, "v3 stores a chunk")
		_, err := e.s3.DeleteObject(context.Background(), &s3.DeleteObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(missing)})
		require.NoError(t, err)

		out, err := e.pruneKeeping(t, prefix, dataset, 2)
		require.Error(t, err, out)
		assert.Contains(t, err.Error(), "version "+ids[2]+" names 1 data object(s) that aren't stored")
		require.Contains(t, anyVersionsUnder(t, e, prefix), ids[0])
	})
}

// TestPrune_KeepsWhatAnInterruptedLegacyCompactionsBackupBuildsOn pins the
// #1858 review round 4's I2 for a compaction this release makes of a legacy
// version: it is interrupted once the compaction is stored at the normalized
// key, and the legacy original removed, before its check, so the backup
// beside it keeps v1, and the store-again key it names is the normalized one.
func TestPrune_KeepsWhatAnInterruptedLegacyCompactionsBackupBuildsOn(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "legacy-interrupted"
	want, ids, dataset := legacyChain(t, e, prefix, 2)
	pruned, kept := ids[0], ids[1]
	interrupt := interruptCompaction(kept)
	raceProxy(t, interrupt)
	out, err := e.pruneKeeping(t, prefix, dataset, 1)
	interrupt.off.Store(true)
	require.Error(t, err, out)
	bak := manifest.UploadKey(prefix, kept, manifest.ManifestFileNameGZ) + preCompactBackupSuffix
	require.Equal(t, []string{bak}, e.backups(t, prefix))
	require.Equal(t, []string{strings.TrimSuffix(bak, preCompactBackupSuffix), bak}, e.manifestObjectsOf(t, prefix, kept),
		"the legacy original is removed")

	out, err = e.pruneKeeping(t, prefix, dataset, 1)
	require.Error(t, err, out)
	assert.Equal(t, ExitError, ExitCode(err), "%v", err)
	assert.Contains(t, out, "Keep: version "+pruned)
	assert.Contains(t, out, "s3://"+e.bucket+"/"+bak)
	assert.Contains(t, out, "store the backup at s3://"+e.bucket+"/"+strings.TrimSuffix(bak, preCompactBackupSuffix))
	require.Contains(t, anyVersionsUnder(t, e, prefix), pruned, "v1 is kept")
	restoresAll(t, "s3://"+e.bucket+"/"+prefix+"/uploads/"+kept, want)
}

// TestPrune_KeepsWhatABackupBesideALegacyManifestBuildsOn pins I2 for a
// compaction a release before v0.52.0 made of a legacy version: the
// compacted manifest at "<prefix>/uploads/", read first, and the backup
// beside the original at "<prefix>//uploads/". A prune read only the backup
// beside the manifest it read.
func TestPrune_KeepsWhatABackupBesideALegacyManifestBuildsOn(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	const prefix = "legacy-doubled"
	_, ids, dataset := legacyChain(t, e, prefix, 2)
	pruned, kept := ids[0], ids[1]
	legacyKey := prefix + "//uploads/" + kept + "/" + manifest.ManifestFileNameGZ
	_, err := e.s3.CopyObject(ctx, &s3.CopyObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(legacyKey + preCompactBackupSuffix),
		CopySource: aws.String(e.bucket + "/" + legacyKey)})
	require.NoError(t, err)
	target := e.manifestOf(t, prefix, kept)
	chain, err := manifest.ResolveChain(ctx, target, func(ctx context.Context, id string) (*manifest.Manifest, error) {
		return manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, id)
	})
	require.NoError(t, err)
	compacted := manifest.MergeChain(chain)
	compacted.PreviousManifestID, compacted.SyncType = "", manifest.SyncTypeFull
	compacted.Bucket, compacted.Prefix, compacted.UploadID, compacted.DatasetID = e.bucket, prefix, kept, dataset
	require.NoError(t, compacted.UploadToS3(ctx, e.s3, true))
	normalizedKey := manifest.UploadKey(prefix, kept, manifest.ManifestFileNameGZ)
	require.Contains(t, e.keys(t, prefix), normalizedKey)

	out, err := e.pruneKeeping(t, prefix, dataset, 1)
	require.Error(t, err, out)
	assert.Equal(t, ExitError, ExitCode(err), "%v", err)
	assert.Contains(t, out, "Keep: version "+pruned)
	assert.Contains(t, out, "s3://"+e.bucket+"/"+legacyKey+preCompactBackupSuffix)
	assert.Contains(t, out, "store the backup at s3://"+e.bucket+"/"+normalizedKey,
		"the key the version's manifest is read from, not the one beside the backup")
	require.Contains(t, anyVersionsUnder(t, e, prefix), pruned, "v1 is kept")
}

// TestPrune_AVersionABackupKeepsSaysSoOnStderrAndExits1 pins the #1858
// review round 4's nit 2: a prune that keeps a version the plan prunes, as
// a backup builds on it, said so on stdout, ended "Nothing to prune", and
// exited 0, so a cron job never saw a backup that blocks pruning. It warns on
// stderr, names the backup and when it was stored, and exits 1, in a dry run
// too.
func TestPrune_AVersionABackupKeepsSaysSoOnStderrAndExits1(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "pin-exits-1"
	_, ids, dataset := compactionRaceChain(t, e, prefix, 2)
	pruned, kept := ids[0], ids[1]
	interrupt := interruptCompaction(kept)
	raceProxy(t, interrupt)
	out, err := e.pruneKeeping(t, prefix, dataset, 1)
	interrupt.off.Store(true)
	require.Error(t, err, out)
	bak := e.requireBackupPending(t, prefix)
	stored := aws.ToTime(e.backupHead(t, bak).LastModified).UTC().Format(time.RFC3339)

	for _, args := range [][]string{nil, {"--dry-run"}} {
		stdout, stderr, err := e.pruneSplit(t, prefix, dataset, 1, args...)
		require.Error(t, err, "%v: %s%s", args, stdout, stderr)
		assert.Equal(t, ExitError, ExitCode(err), "%v: %v", args, err)
		assert.Contains(t, stdout, "Nothing to prune", "%v", args)
		assert.NotContains(t, stdout, "Keep: version", "%v", args)
		assert.Contains(t, stderr, "⚠️", "%v", args)
		assert.Contains(t, stderr, "Keep: version "+pruned, "%v", args)
		assert.Contains(t, stderr, "so prune exits 1", "%v: the line says why, for a job that logs stdout alone (#1858 "+
			"review round 5's N2)", args)
		assert.Contains(t, stderr, "s3://"+e.bucket+"/"+bak, "%v", args)
		assert.Contains(t, stderr, stored, "%v: the backup's LastModified", args)
		require.Contains(t, versionsUnder(t, e, prefix), pruned, "v1 is kept")
	}
}

// TestPrune_PrunesTheRestAndExits1WhileABackupKeepsAVersion pins nit 2 for
// a prune with versions left to remove once a backup keeps one: of a dataset
// forked at v1, the interrupted compaction of the newest branch's version
// keeps v1, and the other branch's v2 is pruned. Prune exits 1 all the same.
func TestPrune_PrunesTheRestAndExits1WhileABackupKeepsAVersion(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	const prefix = "pin-and-prune"
	want, ids, dataset := compactionRaceChain(t, e, prefix, 2)
	v1, v2 := ids[0], ids[1]
	fork := e.manifestOf(t, prefix, v2)
	require.Equal(t, v1, fork.PreviousManifestID)
	fork.UploadID = "20991231-0000000000001858"
	fork.CreatedAt = fork.CreatedAt.Add(time.Hour)
	fork.VersionOrdinal++
	require.NoError(t, fork.UploadToS3(ctx, e.s3, true))
	interrupt := interruptCompaction(fork.UploadID)
	raceProxy(t, interrupt)
	out, err := e.pruneKeeping(t, prefix, dataset, 1)
	interrupt.off.Store(true)
	require.Error(t, err, out)
	e.requireBackupPending(t, prefix)

	stdout, stderr, err := e.pruneSplit(t, prefix, dataset, 1, "--dry-run")
	require.Error(t, err, "a dry run exits 1 too: %s%s", stdout, stderr)
	assert.Equal(t, ExitError, ExitCode(err), "%v", err)
	assert.Contains(t, stdout, "Prune: v2("+v2+")")
	assert.Contains(t, stdout, "Dry run")
	assert.Contains(t, stderr, "Keep: version "+v1)

	stdout, stderr, err = e.pruneSplit(t, prefix, dataset, 1)
	require.Error(t, err, "%s%s", stdout, stderr)
	assert.Equal(t, ExitError, ExitCode(err), "%v", err)
	assert.Contains(t, stdout, "Pruned 1 version(s)")
	assert.Contains(t, stderr, "Keep: version "+v1)
	assert.Equal(t, []string{v1, fork.UploadID}, versionsUnder(t, e, prefix), "v2 is pruned, v1 kept")
	restoresAll(t, "s3://"+e.bucket+"/"+prefix+"/uploads/"+fork.UploadID, want)
}

// TestPrune_ABackupInAnArchiveStorageClass pins the #1858 review round 4's
// nit 1: a backup a lifecycle rule moved to an archive storage class can't
// be read by a GET until it is restored, and every prune of its dataset
// failed with S3's error. Its metadata is in its HEAD, so a backup that
// records its check is passed over; one that doesn't stops the prune, which
// says how to get past it.
func TestPrune_ABackupInAnArchiveStorageClass(t *testing.T) {
	for _, tc := range []struct {
		name    string
		checked bool
	}{
		{"that records its check", true},
		{"that doesn't", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			prefix := "archived-backup"
			want, ids, dataset := compactionRaceChain(t, e, prefix, 2)
			pruned, kept := ids[0], ids[1]
			original, err := e.manifestOf(t, prefix, kept).ToJSONCompressed()
			require.NoError(t, err)
			e.compactAndStop(t, prefix, dataset, kept)
			var meta map[string]string
			if tc.checked {
				meta = map[string]string{compactionMetaKey: compactionChecked}
			}
			bak := e.putBackup(t, prefix, kept, original, types.StorageClassGlacier, meta)

			out, err := e.pruneKeeping(t, prefix, dataset, 1)
			if tc.checked {
				require.NoError(t, err, out)
				assert.Contains(t, out, "Pruned 1 version(s)")
				restoresAll(t, "s3://"+e.bucket+"/"+prefix+"/uploads/"+kept, want)
				return
			}
			require.Error(t, err, out)
			assert.Equal(t, ExitError, ExitCode(err), "%v", err)
			assert.Contains(t, err.Error(), "s3://"+e.bucket+"/"+bak)
			assert.Contains(t, err.Error(), "GLACIER")
			assert.Contains(t, err.Error(), "restore it")
			// #2665 review, rounds 6 and 7: the version is a compaction, so the
			// backup is kept, not deleted.
			assert.Contains(t, err.Error(), "was a compaction when prune read it")
			// Round 8: and once restored, marked checked, or it stays a
			// backup that records no check, and every prune exits 1.
			// #3162: told by the ETag of the manifest prune read.
			assert.Contains(t, err.Error(), "Check whether it is still that object: "+etagCheck3162(e.bucket,
				manifest.UploadKey(prefix, kept, manifest.ManifestFileNameGZ), e.manifestETag3162(t, prefix, kept)))
			assert.Contains(t, err.Error(), "If it matches, the backup marks the compaction: restore it (S3 RestoreObject), and once "+
				"it is restored, record on the backup that its compaction is checked")
			assert.Contains(t, err.Error(), "aws s3api copy-object --bucket "+e.bucket+" --key "+bak+" --copy-source "+e.bucket+"/"+bak+
				" --metadata-directive REPLACE --metadata cargoship-compaction=checked --content-type application/json --content-encoding gzip")
			require.Contains(t, versionsUnder(t, e, prefix), pruned)

			// The advice, followed. The restore, as S3 serves the backup once
			// it is restored: readable, and recording no check.
			e.putBackup(t, prefix, kept, original, types.StorageClassStandard, nil)
			out, err = e.pruneKeeping(t, prefix, dataset, 1)
			require.Error(t, err, "restored alone, it still records no check: %s", out)
			assert.Contains(t, out, "Keep: version "+pruned)
			_, err = e.s3.CopyObject(context.Background(), &s3.CopyObjectInput{
				Bucket: aws.String(e.bucket), Key: aws.String(bak), CopySource: aws.String(e.bucket + "/" + bak),
				MetadataDirective: types.MetadataDirectiveReplace, Metadata: map[string]string{"cargoship-compaction": "checked"},
				ContentType: aws.String("application/json"), ContentEncoding: aws.String("gzip"),
			})
			require.NoError(t, err)
			out, err = e.pruneKeeping(t, prefix, dataset, 1)
			require.NoError(t, err, "marked checked once restored, it clears: %s", out)
			assert.Contains(t, out, "Pruned 1 version(s)")
			assert.Equal(t, []string{bak}, e.backups(t, prefix), "the backup stays")
			restoresAll(t, "s3://"+e.bucket+"/"+prefix+"/uploads/"+kept, want)
		})
	}
}

// TestPrune_ABackupThatCantBeReadDeletesNothing pins that each read of a
// backup fails closed, when prune plans and when it checks again before any
// delete (the #1858 review round 4's K1 to K5): its HEAD refused, its GET
// refused, and a backup that isn't a manifest. A read that failed open kept
// nothing, and prune removed the versions it may build on. Of a chain of
// three versions with the second compacted, prune keeps the last two and
// removes the first, and reads the backup beside the second each time.
func TestPrune_ABackupThatCantBeReadDeletesNothing(t *testing.T) {
	for _, tc := range []struct {
		name string
		// backup is the backup stored beside the compacted version, made
		// from its manifest before the compaction, or nil for none.
		backup func(original []byte) []byte
		// deny picks the reads S3 refuses, if any.
		deny func(r *http.Request) bool
		// late refuses them only once prune has planned, as it checks again.
		late bool
		want string
	}{
		{"its HEAD is refused as prune plans", nil, func(r *http.Request) bool { return r.Method == http.MethodHead }, false,
			"unable to read the backups beside the kept versions, so nothing was changed"},
		{"its GET is refused", func(original []byte) []byte { return original },
			func(r *http.Request) bool { return r.Method == http.MethodGet }, false,
			"unable to read the backups beside the kept versions, so nothing was changed"},
		{"it isn't a manifest", func([]byte) []byte { return []byte("cargoship-test-1858 not a manifest") }, nil, false,
			"isn't a manifest"},
		{"its HEAD is refused as prune checks again", nil, func(r *http.Request) bool { return r.Method == http.MethodHead }, true,
			"the backups beside the kept versions can't be read"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			prefix := "unreadable-backup"
			_, ids, dataset := compactionRaceChain(t, e, prefix, 3)
			kept := ids[1]
			original, err := e.manifestOf(t, prefix, kept).ToJSONCompressed()
			require.NoError(t, err)
			e.compactAndStopKeeping(t, prefix, dataset, kept, 2)
			if tc.backup != nil {
				e.putBackup(t, prefix, kept, tc.backup(original), "", nil)
			}
			// The LIST of the pruned version's objects comes between the plan
			// and the check again.
			list := &raceStep{match: isListOf(prefix + "/uploads/" + ids[0] + "/"), run: func(*http.Request) {}}
			var reads atomic.Int32
			deny := &raceStep{every: true, status: http.StatusForbidden, match: func(r *http.Request) bool {
				if tc.deny == nil || !isBackupRead(kept)(r) || !tc.deny(r) || (tc.late && !list.fired.Load()) {
					return false
				}
				reads.Add(1)
				return true
			}}
			raceProxy(t, list, deny)

			out, err := e.pruneKeeping(t, prefix, dataset, 2)
			deny.off.Store(true)
			require.Error(t, err, out)
			if tc.deny != nil {
				require.NotZero(t, reads.Load(), "S3 refused a read of the backup")
			}
			assert.Equal(t, ExitError, ExitCode(err), "%v", err)
			assert.Contains(t, err.Error(), tc.want)
			require.Contains(t, versionsUnder(t, e, prefix), ids[0], "v1 is kept")
		})
	}
}

// TestPrune_AKeptManifestThatCantBeCheckedAgainDeletesNothing pins the two
// fail-closed branches of the check that a kept self-contained version's
// manifest is still the one listed before any delete: its HEAD refused, and
// the manifest gone.
func TestPrune_AKeptManifestThatCantBeCheckedAgainDeletesNothing(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		want   string
	}{
		{"its HEAD is refused", http.StatusForbidden, "is still the one listed can't be told"},
		{"it is gone", http.StatusNotFound, "changed while prune checked it"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			prefix := "recheck-fails"
			want, ids, dataset := compactionRaceChain(t, e, prefix, 3)
			kept := ids[1]
			e.compactAndStopKeeping(t, prefix, dataset, kept, 2)
			list := &raceStep{match: isListOf(prefix + "/uploads/" + ids[0] + "/"), run: func(*http.Request) {}}
			head := &raceStep{every: true, status: tc.status, match: afterStep(list, isManifestHead(kept))}
			raceProxy(t, list, head)

			out, err := e.pruneKeeping(t, prefix, dataset, 2)
			head.off.Store(true)
			require.True(t, list.fired.Load(), "prune listed what it deletes")
			require.Error(t, err, out)
			assert.Equal(t, ExitError, ExitCode(err), "%v", err)
			assert.Contains(t, err.Error(), "refusing to delete anything")
			assert.Contains(t, err.Error(), "the manifest of version "+kept)
			assert.Contains(t, err.Error(), tc.want)
			require.Contains(t, versionsUnder(t, e, prefix), ids[0], "v1 is kept")
			restoresAll(t, "s3://"+e.bucket+"/"+prefix+"/uploads/"+ids[2], want)
		})
	}
}

// TestPrune_TheUndoKeepsTheBackupWhenItCantTellAVersionIsStored pins the
// unsure branch of the check once an undo is stored: S3 refuses the HEAD of
// the version the undone one builds on again, so whether it is stored can't
// be told, and the backup is kept. Failing open, the undo removed the
// backup and said the version built on its versions as before.
func TestPrune_TheUndoKeepsTheBackupWhenItCantTellAVersionIsStored(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "undo-unsure"
	_, ids, dataset := compactionRaceChain(t, e, prefix, 2)
	pruned, kept := ids[0], ids[1]
	var balanceOut string
	var balanceErr error
	balance := e.balanceOnTheCompaction(prefix, kept, pruned, &balanceOut, &balanceErr)
	undo := &raceStep{match: afterStep(balance, isManifestWrite(kept)), run: func(*http.Request) {}}
	deny := &raceStep{every: true, status: http.StatusForbidden, match: afterStep(undo, isManifestHead(pruned))}
	raceProxy(t, balance, undo, deny)

	out, err := e.pruneKeeping(t, prefix, dataset, 1)
	deny.off.Store(true)
	require.NoError(t, balanceErr, balanceOut)
	require.True(t, undo.fired.Load(), "the undo is stored")
	require.Error(t, err, out)
	assert.Equal(t, ExitError, ExitCode(err), "%v", err)
	assert.Contains(t, err.Error(), "so the compaction is undone")
	assert.Contains(t, err.Error(), "is still stored can't be told")
	assert.NotContains(t, err.Error(), "as before")
	bak := e.requireBackupPending(t, prefix)
	assert.Contains(t, err.Error(), "s3://"+e.bucket+"/"+bak)
	assert.Equal(t, pruned, e.manifestOf(t, prefix, kept).PreviousManifestID, "v2 builds on v1 again")
}

// TestPrune_TheUndoOfALegacyCompaction pins the undo of a compaction of a
// legacy version that another command's rewrite of v1 undoes: it stores v2's
// manifest from before it at the normalized key, where the compaction is, on
// condition that the compaction is still there (#1858 review round 5), so v2
// still has one manifest, and the backup goes.
func TestPrune_TheUndoOfALegacyCompaction(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	const prefix = "legacy-undo"
	want, ids, dataset := legacyChain(t, e, prefix, 2)
	pruned, kept := ids[0], ids[1]
	raceProxy(t, &raceStep{match: isManifestWrite(kept), after: true, run: func(*http.Request) {
		m := e.manifestOf(t, prefix, pruned)
		m.Hostname = "cargoship-test-1858-another-command"
		data, err := m.ToJSONCompressed()
		require.NoError(t, err)
		_, err = e.s3.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(e.bucket),
			Key: aws.String(prefix + "//uploads/" + pruned + "/" + manifest.ManifestFileNameGZ), Body: bytes.NewReader(data)})
		require.NoError(t, err)
	}})

	out, err := e.pruneKeeping(t, prefix, dataset, 1)
	require.Error(t, err, out)
	assert.Contains(t, err.Error(), "so the compaction is undone")
	assert.Equal(t, []string{manifest.UploadKey(prefix, kept, manifest.ManifestFileNameGZ)}, e.manifestObjectsOf(t, prefix, kept),
		"v2 has one manifest, at the normalized key, and the undo removes the backup")
	assert.Equal(t, pruned, e.manifestOf(t, prefix, kept).PreviousManifestID, "v2 builds on v1 again")
	restoresAll(t, "s3://"+e.bucket+"/"+prefix+"/uploads/"+kept, want)
}
