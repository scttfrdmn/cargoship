//go:build integration

package cmd

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// manifestETag3162 is the ETag S3 gives the manifest of upload id under
// prefix now.
func (e *uploadEmulator) manifestETag3162(t *testing.T, prefix, id string) string {
	t.Helper()
	return aws.ToString(e.backupHead(t, manifest.UploadKey(prefix, id, manifest.ManifestFileNameGZ)).ETag)
}

// etagCheck3162 is the check a prune message gives that the manifest at key
// is still the object prune read (#3162), whose ETag `aws s3api head-object
// --query ETag --output text` prints as etag, in S3's quotes (the #3201
// review, round 2).
func etagCheck3162(bucket, key, etag string) string {
	return "read its ETag (`aws s3api head-object --bucket " + shellArg(bucket) + " --key " + shellArg(key) +
		" --query ETag --output text`), and compare it to " + etag + " (or to " + strings.Trim(etag, `"`) +
		", on a store that gives ETags without quotes)"
}

// assertNoManifestParse3162 checks that msg gives no check that reads a
// manifest's content: the pipe to gunzip and jq #3162 replaced, which
// PowerShell doesn't run.
func assertNoManifestParse3162(t *testing.T, msg string) {
	t.Helper()
	for _, s := range []string{"jq", "gunzip", "pipefail", "BUILDS-ON", "prints COMPACTION"} {
		assert.NotContains(t, msg, s)
	}
}

// TestPrune_APinsAdviceChecksTheManifestPruneRead_3162 pins #3162 for a
// backup that records no check, beside a compaction, which keeps the
// version it builds on. Its advice was to check the version's manifest
// with `(set -o pipefail; aws s3 cp … - | gunzip | jq -er …)`, which
// PowerShell doesn't run, and which needs gunzip and jq. It now names the
// ETag of the manifest prune read, with the HEAD that shows it, and what to
// do when it is another: here, another command stored the manifest again
// after prune listed it, so the advice names the ETag as listed, and the
// HEAD shows another, so the advice is to run prune again. That prune names
// the new one, and the advice followed from there clears the backup.
func TestPrune_APinsAdviceChecksTheManifestPruneRead_3162(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "pin-check-3162"
	want, ids, dataset := compactionRaceChain(t, e, prefix, 2)
	pruned, kept := ids[0], ids[1]
	key := manifest.UploadKey(prefix, kept, manifest.ManifestFileNameGZ)
	original, err := e.manifestOf(t, prefix, kept).ToJSONCompressed()
	require.NoError(t, err)
	e.compactAndStop(t, prefix, dataset, kept)
	bak := e.putBackup(t, prefix, kept, original, types.StorageClassStandard, nil)
	listed := e.manifestETag3162(t, prefix, kept)

	// Once prune has listed the manifests, and before it reads the backup,
	// another command stores the compacted version's manifest again.
	rewrite := &raceStep{match: func(r *http.Request) bool {
		return r.Method == http.MethodHead && strings.HasSuffix(r.URL.Path, "/"+bak)
	}, run: func(*http.Request) {
		m := e.manifestOf(t, prefix, kept)
		m.Hostname = "cargoship-test-3162-another-command"
		assert.NoError(t, m.UploadToS3(context.Background(), e.s3, true))
	}}
	raceProxy(t, rewrite)
	stdout, stderr, err := e.pruneSplit(t, prefix, dataset, 1)
	rewrite.off.Store(true)
	require.True(t, rewrite.fired.Load(), "prune read the backup:\n%s%s", stdout, stderr)
	require.Error(t, err, "%s%s", stdout, stderr)
	assert.Equal(t, ExitError, ExitCode(err), "%v", err)
	assert.Contains(t, stderr, "Keep: version "+pruned)
	now := e.manifestETag3162(t, prefix, kept)
	require.NotEqual(t, listed, now, "another command stored the manifest again")
	assert.Contains(t, stderr, etagCheck3162(e.bucket, key, listed), "the ETag of the manifest prune read")
	assert.NotContains(t, stderr, now, "not the ETag of one it didn't")
	assert.Contains(t, stderr, "If it doesn't match, the manifest changed since")
	assertNoManifestParse3162(t, stderr)

	// The advice, followed: the HEAD shows another ETag, so prune is run
	// again, and it names the manifest it reads now.
	stdout, stderr, err = e.pruneSplit(t, prefix, dataset, 1)
	require.Error(t, err, "%s%s", stdout, stderr)
	assert.Contains(t, stderr, etagCheck3162(e.bucket, key, now))
	// The HEAD shows it, so the backup marks the compaction, and is marked
	// checked, as the advice's copy-object does.
	assert.Contains(t, stderr, "If it matches, the backup marks the compaction: record on the backup that its compaction "+
		"is checked")
	_, err = e.s3.CopyObject(context.Background(), &s3.CopyObjectInput{
		Bucket: aws.String(e.bucket), Key: aws.String(bak), CopySource: aws.String(e.bucket + "/" + bak),
		MetadataDirective: types.MetadataDirectiveReplace, Metadata: map[string]string{compactionMetaKey: compactionChecked},
		ContentType: aws.String("application/json"), ContentEncoding: aws.String("gzip"),
	})
	require.NoError(t, err)
	out, err := e.pruneKeeping(t, prefix, dataset, 1)
	require.NoError(t, err, out)
	assert.Contains(t, out, "Pruned 1 version(s)")
	restoresAll(t, "s3://"+e.bucket+"/"+prefix+"/uploads/"+kept, want)
}

// TestPrune_ALeftoverBackupsDryRunExitsAsTheRunDoes_3162 pins #3162 for a
// backup beside a version that still builds on the version before it. The
// prune's error said to check the version's manifest with a pipe to gunzip
// and jq; it now names the ETag of the manifest prune read, and its dry run,
// which didn't look for the backup and exited 0, says what the prune does,
// with the same advice, and exits 1. Nothing is changed by either.
func TestPrune_ALeftoverBackupsDryRunExitsAsTheRunDoes_3162(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "leftover-dry-run-3162"
	want, ids, dataset := compactionRaceChain(t, e, prefix, 2)
	pruned, kept := ids[0], ids[1]
	key := manifest.UploadKey(prefix, kept, manifest.ManifestFileNameGZ)
	bak := key + preCompactBackupSuffix
	_, err := e.s3.CopyObject(context.Background(), &s3.CopyObjectInput{Bucket: aws.String(e.bucket),
		CopySource: aws.String(e.bucket + "/" + key), Key: aws.String(bak)})
	require.NoError(t, err)
	before := e.keys(t, prefix)
	read := etagCheck3162(e.bucket, key, e.manifestETag3162(t, prefix, kept))
	del := "If it matches, the backup marks no compaction: delete it (`aws s3api delete-object --bucket " + shellArg(e.bucket) +
		" --key " + shellArg(bak) + "`)"
	// The #3201 review, round 3: the backup may be the one a prune running
	// meanwhile stored, which its undo reads.
	wait := "Don't act on this while another prune of this dataset may be running: the backup may be the one it " +
		"stored, which its undo reads. If none is running, the backup is left over"

	stdout, stderr, err := e.pruneSplit(t, prefix, dataset, 1, "--dry-run")
	require.Error(t, err, "a dry run exits 1, as the prune does:\n%s%s", stdout, stderr)
	assert.Equal(t, ExitError, ExitCode(err), "%v", err)
	assert.Contains(t, stdout, "Dry run")
	assert.Contains(t, stdout, "the prune without --dry-run doesn't compact upload "+kept)
	assert.Contains(t, stdout, "s3://"+e.bucket+"/"+bak)
	assert.Contains(t, stdout, read)
	assert.Contains(t, stdout, del)
	assert.Contains(t, stdout, wait)
	assertNoManifestParse3162(t, stdout+stderr)
	// The #3201 review, round 5: the census doesn't name again a backup
	// the prune's own message names, by its key.
	assert.NotContains(t, stderr, "ℹ️  The backup", "the dry run names the backup once")
	assert.Equal(t, before, e.keys(t, prefix), "the dry run changes nothing")

	out, err := e.pruneKeeping(t, prefix, dataset, 1)
	require.Error(t, err, out)
	assert.Equal(t, ExitError, ExitCode(err), "%v", err)
	assert.Contains(t, err.Error(), "another prune is compacting upload "+kept)
	assert.Contains(t, err.Error(), read)
	assert.Contains(t, err.Error(), del)
	assert.Contains(t, err.Error(), wait)
	assertNoManifestParse3162(t, err.Error())
	assert.NotContains(t, out, "ℹ️  The backup", "the prune names the backup once, in its error")
	assert.Equal(t, before, e.keys(t, prefix), "nor does the prune")

	// The advice, followed: the HEAD shows the ETag prune read, so the
	// backup is deleted, and the next prune, and its dry run, compact.
	require.Contains(t, read, e.manifestETag3162(t, prefix, kept))
	e.removeBackups(t, prefix)
	stdout, stderr, err = e.pruneSplit(t, prefix, dataset, 1, "--dry-run")
	require.NoError(t, err, "%s%s", stdout, stderr)
	assert.Contains(t, stdout, "Compact: upload "+kept)
	out, err = e.pruneKeeping(t, prefix, dataset, 1)
	require.NoError(t, err, out)
	assert.Contains(t, out, "Pruned 1 version(s)")
	assert.NotContains(t, versionsUnder(t, e, prefix), pruned)
	restoresAll(t, "s3://"+e.bucket+"/"+prefix+"/uploads/"+kept, want)
}
