//go:build integration

package cmd

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// damageManifest1849 overwrites the manifest of upload id under prefix with
// bytes that aren't gzip, as a damaged object reads, and returns its key.
func damageManifest1849(t *testing.T, e *uploadEmulator, prefix, id string) string {
	t.Helper()
	key := manifest.UploadKey(prefix, id, manifest.ManifestFileNameGZ)
	_, err := e.s3.PutObject(context.Background(), &s3.PutObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(key),
		Body: strings.NewReader("cargoship-test 1849: not a gzip manifest")})
	require.NoError(t, err)
	return key
}

// removeObject1849 deletes key, as an operator removes a manifest that can't
// be repaired.
func removeObject1849(t *testing.T, e *uploadEmulator, key string) {
	t.Helper()
	_, err := e.s3.DeleteObject(context.Background(), &s3.DeleteObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(key)})
	require.NoError(t, err)
}

// TestRunOneSync_AnUnreadableManifestNamesAWayThatWorks pins #1849's first
// item. A cycle that reads S3 refused when a manifest under its writer
// prefix couldn't be read, and named the `cargoship sync --force` that
// starts a new full version. That sync ran, but the next cycle failed the
// same way: each lists every manifest under the prefix and is refused while
// one can't be read, since it may be the newest version. The refusal names
// no full version for that cause now. It says to make the manifest readable,
// or to remove one that can't be repaired, and with it removed the next
// cycle runs.
func TestRunOneSync_AnUnreadableManifestNamesAWayThatWorks(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 1849 a\n", "b.txt": "cargoship-test 1849 b\n"})
	p := fleetCycleParams(t, e, src, e.s3)
	p.manifestCache = nil
	first, err := runOneSync(ctx, p)
	require.NoError(t, err)
	key := damageManifest1849(t, e, p.prefix, first.Result.UploadID)

	touchFile(t, src, "a.txt", "cargoship-test 1849 a, v2\n", time.Now().Add(-time.Hour))
	_, err = runOneSync(ctx, p)
	require.Error(t, err)
	t.Log(err)
	msg := err.Error()
	assert.Contains(t, msg, "exist but could not be read", "it names the manifest")
	assert.Contains(t, msg, first.Result.UploadID)
	assert.NotContains(t, msg, "cargoship sync --force", "a full version doesn't get past an unreadable manifest")
	assert.Contains(t, msg, "A full version doesn't get past this: every cycle of this writer lists the manifests under s3://"+
		e.bucket+"/"+p.prefix+"/uploads/")
	assert.Contains(t, msg, "removed by hand, which gives up its version")
	assert.Contains(t, msg, "`cargoship delete s3://"+e.bucket+"/"+p.prefix+"/uploads/<upload-id>`")

	// The full version the refusal named doesn't help: it runs, and the next
	// cycle is refused the same way.
	var out bytes.Buffer
	c := NewSyncCmd()
	c.SetArgs(append(shellWords(t, strings.TrimPrefix(fleetForceSyncCommand(p), "cargoship sync ")), "--quiet"))
	c.SetOut(&out)
	c.SetErr(&out)
	c.SilenceUsage = true
	require.NoError(t, c.Execute(), out.String())
	_, err = runOneSync(ctx, p)
	require.Error(t, err, "a full version leaves the unreadable manifest where it is")
	assert.Contains(t, err.Error(), "exist but could not be read")

	removeObject1849(t, e, key)
	res, err := runOneSync(ctx, p)
	require.NoError(t, err, "with the manifest removed, the cycle runs")
	assert.Equal(t, deltaSourceS3, res.DeltaSource)
}

// TestSync_AnUnreadableManifestNamesAWayThatWorks is #1849's first item for
// `cargoship sync`, which said to rerun with --force. That run went through,
// and starts a new dataset, but the next sync failed the same way.
func TestSync_AnUnreadableManifestNamesAWayThatWorks(t *testing.T) {
	e := newUploadEmulator(t)
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 1849 a\n"})
	const prefix = "unreadable-1849"
	require.NoError(t, e.sync(t, src, prefix))
	ids := syncUploadIDs(t, e, prefix)
	require.Len(t, ids, 1)
	key := damageManifest1849(t, e, prefix, ids[0])

	err := e.sync(t, src, prefix)
	require.Error(t, err)
	t.Log(err)
	assert.Contains(t, err.Error(), "exist but could not be read")
	assert.NotContains(t, err.Error(), "--force", "a full version doesn't get past an unreadable manifest")
	assert.Contains(t, err.Error(), "A full version doesn't get past this: every sync to this prefix lists the manifests "+
		"under s3://"+e.bucket+"/"+prefix+"/uploads/")

	require.NoError(t, e.sync(t, src, prefix, "--force"), "--force gets one run through")
	err = e.sync(t, src, prefix)
	require.Error(t, err, "and the next sync is refused the same way")
	assert.Contains(t, err.Error(), "exist but could not be read")

	removeObject1849(t, e, key)
	require.NoError(t, e.sync(t, src, prefix), "with the manifest removed, sync runs")
}

// TestSync_AFullVersionThatDropsExcludedFilesIsGuarded checks #1849's second
// item. #1828's upgrading note says to run a full version with the watch
// path's excludes when an earlier bare `sync --force` stored the files they
// keep out. When those files are most of the dataset, the #1639 guard
// refuses that full version, and its refusal names new excludes as a cause
// and --max-delete-percent as the way past; with it, the full version leaves
// them out. The guard keeps counting excluded paths: a pattern that keeps out
// more than meant is just what it is there to catch.
func TestSync_AFullVersionThatDropsExcludedFilesIsGuarded(t *testing.T) {
	e := newUploadEmulator(t)
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 1849 a\n", "b.tmp": "cargoship-test 1849 b\n",
		"c.tmp": "cargoship-test 1849 c\n", "d.tmp": "cargoship-test 1849 d\n"})
	const prefix = "excluded-full-1849"
	require.NoError(t, e.sync(t, src, prefix, "--force"), "the bare full version, with the excluded files")

	err := e.sync(t, src, prefix, "--force", "--exclude", "*.tmp")
	require.Error(t, err)
	t.Log(err)
	var capErr *manifest.DeletionCapError
	require.ErrorAs(t, err, &capErr)
	assert.Contains(t, err.Error(), "new excludes")
	assert.Contains(t, err.Error(), "raise the cap with --max-delete-percent")
	assert.Contains(t, err.Error(), "75%, over the 50% cap")

	// #1849 review round 2: ghost-ship.md says to raise the cap a little
	// above the percent reported, not to 100, which turns the check off.
	require.Error(t, e.sync(t, src, prefix, "--force", "--exclude", "*.tmp", "--max-delete-percent", "74"),
		"a cap below the percent reported still refuses it")
	require.NoError(t, e.sync(t, src, prefix, "--force", "--exclude", "*.tmp", "--max-delete-percent", "80"))
	vs := deletionTestVersions(t, e, prefix)
	require.Len(t, vs, 2)
	assert.Equal(t, []string{"a.txt"}, syncedPaths(t, e, prefix, vs[1]), "the full version leaves the excluded files out")
}
