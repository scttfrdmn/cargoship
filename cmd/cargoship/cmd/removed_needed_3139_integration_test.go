//go:build integration

package cmd

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// holdManifestPUT takes every manifest object of upload id under prefix out
// of the bucket and returns the PUT that stores them again: the version's
// manifest PUT held, as a sync that checked the version it builds on just
// before its PUT holds it while S3 is slow to answer (#3139).
func holdManifestPUT(t *testing.T, e *uploadEmulator, prefix, id string) func() {
	t.Helper()
	ctx := context.Background()
	held := map[string][]byte{}
	for _, k := range e.keysUnder(t, prefix, id) {
		if !strings.Contains(k[strings.LastIndex(k, "/")+1:], "manifest") {
			continue
		}
		out, err := e.s3.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(k)})
		require.NoError(t, err)
		body, err := io.ReadAll(out.Body)
		_ = out.Body.Close()
		require.NoError(t, err)
		held[k] = body
		_, err = e.s3.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(k)})
		require.NoError(t, err)
	}
	require.NotEmpty(t, held, "upload %s's manifest is held", id)
	return func() {
		for k, body := range held {
			_, err := e.s3.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(k),
				Body: bytes.NewReader(body)})
			assert.NoError(t, err)
		}
	}
}

// isDeleteObjects picks a DeleteObjects request, the batch delete and prune
// delete with.
func isDeleteObjects(r *http.Request) bool {
	return r.Method == http.MethodPost && r.URL.Query().Has("delete")
}

// publishAtFirstDelete stores the held manifest once, at the first
// DeleteObjects request: before the emulator gets it, after every check the
// command makes before its deletes, or, with before false, once it has
// answered it, between the data deletes and the manifest's. It reports
// whether the manifest was stored.
func publishAtFirstDelete(t *testing.T, before bool, publish func()) *atomic.Bool {
	t.Helper()
	var published atomic.Bool
	compactionHook(t, isDeleteObjects, before, func(*http.Request) {
		publish()
		published.Store(true)
	})
	return &published
}

// TestDelete_AVersionPublishedDuringItsDeletesIsNamed pins #3139 for delete.
// delete re-checks for dependents just before its deletes, but nothing fences
// a version published after that re-check: a cron sync that built on the
// upload verified it just before its manifest PUT, which landed after the
// delete's last listing. The delete removed the version the new one builds
// on, exited 0, and the new version didn't restore. delete now lists the
// versions again once it has deleted, and exits 1 naming each version that
// needs what it removed, with what still restores and how to back the files
// up again.
//
// v2 builds on v1. Its manifest PUT is held until delete of v1 sends its
// first DeleteObjects: before the emulator answers that (before the data
// deletes), and after it (between the data deletes and the manifest's).
func TestDelete_AVersionPublishedDuringItsDeletesIsNamed(t *testing.T) {
	for _, c := range []struct {
		name   string
		before bool
	}{
		{"before the data deletes", true},
		{"between the data deletes and the manifest's", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			const prefix = "f4-3139-delete"
			src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 3139 a\n"})
			require.NoError(t, e.sync(t, src, prefix))
			touchFile(t, src, "b.txt", "cargoship-test 3139 b\n", time.Now().Add(-time.Hour))
			require.NoError(t, e.sync(t, src, prefix))
			vs := deletionTestVersions(t, e, prefix)
			require.Len(t, vs, 2)
			v1, v2 := vs[0].UploadID, vs[1].UploadID
			require.Equal(t, v1, vs[1].PreviousManifestID, "v2 builds on v1")

			published := publishAtFirstDelete(t, c.before, holdManifestPUT(t, e, prefix, v2))
			require.Len(t, deletionTestVersions(t, e, prefix), 1, "v1 has no dependent when delete looks")

			out, err := runOut(t, NewDeleteCmd(), "s3://"+e.bucket+"/"+prefix+"/uploads/"+v1, "--yes",
				"--region", testRegion)
			require.True(t, published.Load(), "v2's manifest was stored during the delete:\n%s", out)
			require.Error(t, err, "v2, published during the delete, builds on v1, which it removed:\n%s", out)
			assert.Contains(t, err.Error(), v2, "the error names the version that needs what it removed")
			assert.Contains(t, err.Error(), "builds on upload "+v1)
			assert.Contains(t, err.Error(), "sync --force", "the error says how to back the files up again")
			assert.NotContains(t, out, "Deletion complete")
			left := deletionTestVersions(t, e, prefix)
			require.Len(t, left, 1, "v1 is deleted; v2 is stored")
			assert.Equal(t, v2, left[0].UploadID)

			// Until a full version is stored, a sync is refused on v2's
			// broken chain, and names --force.
			err = e.sync(t, src, prefix)
			require.Error(t, err, "a sync builds on v2, whose chain is broken")
			assert.Contains(t, err.Error(), "--force")
			// The recovery the error gives: a full version, then the delete
			// of v2, which doesn't restore.
			require.NoError(t, e.sync(t, src, prefix, "--force"))
			out, err = runOut(t, NewDeleteCmd(), "s3://"+e.bucket+"/"+prefix+"/uploads/"+v2, "--yes", "--region", testRegion)
			require.NoError(t, err, out)
			left = deletionTestVersions(t, e, prefix)
			require.Len(t, left, 1, "the full version is all that is left")
			assert.Empty(t, left[0].PreviousManifestID, "it builds on nothing")
			assert.Len(t, effectivePaths(t, e, prefix, left[0]), 2, "it holds every file")
		})
	}
}

// TestPrune_AVersionPublishedDuringItsDeletesIsNamed pins #3139 for dataset
// prune --keep-last. prune lists the versions again just before its deletes,
// and the comment there accepted the window after: a version published in it
// that builds on a version the prune removes, as `upload --incremental` of
// that version writes, or a fork, wasn't seen. The prune removed the version
// it builds on, exited 0, and the new version didn't restore. prune now lists
// the versions again once it has deleted, and exits 1 naming each version
// that needs what it removed.
//
// fork builds on v1, as do v2 and then v3 on v2. fork's manifest PUT is held
// until the prune of every version but v3 and v2 sends its first
// DeleteObjects, after it compacted v2.
func TestPrune_AVersionPublishedDuringItsDeletesIsNamed(t *testing.T) {
	e := newUploadEmulator(t)
	const prefix = "f4-3139-prune"
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 3139 a\n", "b.txt": "cargoship-test 3139 b\n"})
	require.NoError(t, e.sync(t, src, prefix))
	v1 := deletionTestVersions(t, e, prefix)[0].UploadID

	at := time.Now().Add(-time.Hour)
	touchFile(t, src, "a.txt", "cargoship-test 3139 a, the fork's\n", at)
	require.NoError(t, e.sync(t, src, prefix))
	vs := deletionTestVersions(t, e, prefix)
	require.Len(t, vs, 2)
	fork := vs[1].UploadID
	require.Equal(t, v1, vs[1].PreviousManifestID, "fork builds on v1")
	publish := holdManifestPUT(t, e, prefix, fork)

	touchFile(t, src, "a.txt", "cargoship-test 3139 a, v2's\n", at.Add(time.Minute))
	require.NoError(t, e.sync(t, src, prefix))
	touchFile(t, src, "b.txt", "cargoship-test 3139 b, v3's\n", at.Add(2*time.Minute))
	require.NoError(t, e.sync(t, src, prefix))
	vs = deletionTestVersions(t, e, prefix)
	require.Len(t, vs, 3)
	v2, v3 := vs[1].UploadID, vs[2].UploadID
	require.Equal(t, v1, vs[1].PreviousManifestID, "v2 builds on v1")
	require.Equal(t, v2, vs[2].PreviousManifestID, "v3 builds on v2")
	dataset, err := manifest.DatasetIDOf(t.Context(), vs[0], nil)
	require.NoError(t, err)

	published := publishAtFirstDelete(t, true, publish)
	out, err := runOut(t, NewDatasetCmd(), "prune", "s3://"+e.bucket+"/"+prefix, "--dataset-id", dataset,
		"--keep-last", "2", "--force", "--region", testRegion)
	require.True(t, published.Load(), "fork's manifest was stored during the prune:\n%s", out)
	require.Error(t, err, "fork, published during the prune, builds on v1, which it removed:\n%s", out)
	assert.Contains(t, err.Error(), fork, "the error names the version that needs what it removed")
	assert.Contains(t, err.Error(), "builds on upload "+v1)
	assert.NotContains(t, err.Error(), v3, "v3 is whole")
	left := map[string]bool{}
	for _, m := range deletionTestVersions(t, e, prefix) {
		left[m.UploadID] = true
	}
	assert.Equal(t, map[string]bool{fork: true, v2: true, v3: true}, left, "v1 is pruned; the rest are stored")
}
