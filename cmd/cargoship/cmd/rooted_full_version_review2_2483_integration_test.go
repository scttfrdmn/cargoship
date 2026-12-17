//go:build integration

package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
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

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// moveBack2483 moves each of rooted, the keys rootUpload returned, back to
// its key without the leading slash, as `aws s3 mv --recursive s3://b//x/
// s3://b/x/` moves them: the version's manifest still records "/x", and
// nothing of it is under /x/uploads/<id>/, so a prune isn't refused for a
// version held rooted.
func (e *uploadEmulator) moveBack2483(t *testing.T, rooted []string) {
	t.Helper()
	ctx := context.Background()
	for _, k := range rooted {
		body := e.objectBody(t, k)
		e.deleteKeys(t, k)
		_, err := e.s3.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(e.bucket),
			Key: aws.String(strings.TrimPrefix(k, "/")), Body: bytes.NewReader(body)})
		require.NoError(t, err)
	}
}

// TestPrune_AnUploadIncrementalOnAFullVersionKeepsTheFilesItLeftOut pins
// #2483's review round 2, I3. A full version that leaves files out records
// that it doesn't track deletes (TrackDeletes false), so `dataset prune`
// refuses to drop the files only older versions hold (KeepsDeletedFiles).
// The next `upload --incremental` on it recorded nothing, so a prune that
// kept the two lost that protection: it deleted the older versions, and the
// only copy of those files, with a warning. It now records false when the
// version it builds on does, as a sync's next version would.
func TestPrune_AnUploadIncrementalOnAFullVersionKeepsTheFilesItLeftOut(t *testing.T) {
	for _, tc := range []struct {
		name string
		// rooted: version 2 is upload's full version in place of a chain
		// with a version held rooted (#2141); a sync --force one otherwise.
		rooted bool
	}{
		{name: "on upload's full version in place of a version held rooted", rooted: true},
		{name: "on a sync --force version"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newVersionedUploadEmulator(t)
			ctx := context.Background()
			const prefix = "x"
			src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 2483 a\n", "b.txt": "cargoship-test 2483 b\n",
				"c.txt": "cargoship-test 2483 c\n", "d.txt": "cargoship-test 2483 d\n"})
			sync := func(args ...string) (string, error) {
				return runOut(t, NewSyncCmd(), append([]string{src, "s3://" + e.bucket + "/" + prefix, "--region", testRegion},
					args...)...)
			}
			var out string
			var err error
			if tc.rooted {
				out, err = e.upload(t, src, prefix)
			} else {
				out, err = sync()
			}
			require.NoError(t, err, out)
			v1 := e.newUploadID(t, prefix)
			m1, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, v1)
			require.NoError(t, err)
			var rooted []string
			if tc.rooted {
				rooted = e.rootUpload(t, prefix, v1)
			}
			for _, name := range []string{"b.txt", "c.txt", "d.txt"} {
				require.NoError(t, os.Remove(filepath.Join(src, name)))
			}
			known := uploadIDs(e.keys(t, prefix), prefix)
			if tc.rooted {
				out, err = e.upload(t, src, prefix, "--incremental", "--prev-manifest", e.prevManifestFile(t, prefix, v1),
					"--max-delete-percent", "100")
			} else {
				out, err = sync("--force", "--max-delete-percent", "100")
			}
			require.NoError(t, err, out)
			v2 := e.newUploadID(t, prefix, known...)
			m2, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, v2)
			require.NoError(t, err)
			require.Empty(t, m2.PreviousManifestID, "the test needs a full version 2")
			require.NotNil(t, m2.TrackDeletes)
			require.False(t, *m2.TrackDeletes)
			if tc.rooted {
				e.moveBack2483(t, rooted) // so the prune isn't refused for a version held rooted
			}

			touchFile(t, src, "e.txt", "cargoship-test 2483 e\n", time.Now().Add(-time.Hour))
			known = uploadIDs(e.keys(t, prefix), prefix)
			out, err = e.upload(t, src, prefix, "--incremental", "--prev-manifest", e.prevManifestFile(t, prefix, v2))
			require.NoError(t, err, out)
			v3 := e.newUploadID(t, prefix, known...)
			m3, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, v3)
			require.NoError(t, err)
			require.Equal(t, v2, m3.PreviousManifestID, "version 3 builds on version 2")

			id, err := manifest.DatasetIDOf(ctx, m1, nil)
			require.NoError(t, err)
			before := e.bucketState(t, prefix)
			out, err = runOut(t, NewDatasetCmd(), "prune", "s3://"+e.bucket+"/"+prefix, "--dataset-id", id,
				"--keep-last", "2", "--force", "--region", testRegion)
			require.Error(t, err, "a prune that drops the files version 2 left out, which only version 1 holds:\n%s", out)
			t.Log(err)
			assert.Contains(t, err.Error(), "refusing to prune: the kept versions record")
			assert.Contains(t, err.Error(), "3 file(s)")
			assert.Contains(t, err.Error(), "b.txt")
			if tc.rooted {
				assert.Contains(t, err.Error(), "#2141", "it names the full version that left them out")
			}
			assert.Equal(t, before, e.bucketState(t, prefix), "nothing is deleted")
			if assert.NotNil(t, m3.TrackDeletes, "version 3 records whether it tracks deletes") {
				assert.False(t, *m3.TrackDeletes, "as the version it builds on records")
			}
		})
	}
}

// TestUpload_IncrementalMaxDeletePercentCapsTheFilesARunLeavesOut pins
// #2483's review round 2, nit 1. `upload --incremental --max-delete-percent`
// set only the cap of the full version stored in place of a chain with a
// version held rooted (#2141), so on any other chain it was accepted and did
// nothing. As sync's, it now also sets the largest share of the files a run
// may leave out because they changed while it read them (#1766), and the
// refusal names it. A version built on a plain upload records no
// TrackDeletes, as before: only one built on a version that records false
// does (I3).
func TestUpload_IncrementalMaxDeletePercentCapsTheFilesARunLeavesOut(t *testing.T) {
	for _, tc := range []struct {
		name   string
		args   []string
		capped bool
	}{
		{name: "the default cap"},
		{name: "--max-delete-percent 40", args: []string{"--max-delete-percent", "40"}, capped: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			ctx := context.Background()
			const prefix = "cap-2483"
			src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 2483 a\n", "b.txt": "cargoship-test 2483 b\n"})
			rw := &rewriteOnPut1766{t: t, next: http.DefaultTransport, suffix: "/files/live.db", path: filepath.Join(src, "live.db")}
			// Before version 1: the command caches its S3 client by bucket, and so the proxy.
			t.Setenv("AWS_ENDPOINT_URL", proxiedEndpoint(t, rw))
			out, err := e.upload(t, src, prefix)
			require.NoError(t, err, out)
			v1 := e.newUploadID(t, prefix)
			touchFile(t, src, "c.txt", "cargoship-test 2483 c\n", time.Now().Add(-time.Hour))
			touchFile(t, src, "live.db", strings.Repeat("x", live1766Size), time.Now().Add(-2*time.Hour))
			known := uploadIDs(e.keys(t, prefix), prefix)

			out, err = e.upload(t, src, prefix, append([]string{"--incremental", "--prev-manifest",
				e.prevManifestFile(t, prefix, v1)}, tc.args...)...)
			t.Log(out)
			require.Error(t, err, "live.db changes during each PUT of it, so the run leaves it out")
			assert.Equal(t, 3, rw.puts, "live.db was sent three times")
			var left *pipeline.SkippedFilesError
			if tc.capped {
				assert.False(t, errors.As(err, &left), "1 of the 2 files left out is over the cap: %v", err)
				assert.Contains(t, out, "refusing to record the upload: it left out 1 of 2 files (more than 40%)")
				assert.Contains(t, out, "--max-delete-percent (100 turns the cap off)", "it names the flag that sets the cap")
				assert.ElementsMatch(t, known, uploadIDs(e.keys(t, prefix), prefix), "no version is recorded")
				return
			}
			require.ErrorAs(t, err, &left, "1 of the 2 files left out is within the default cap")
			m2, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, left.UploadID)
			require.NoError(t, err, "the run wrote its manifest")
			assert.Equal(t, map[string]bool{"c.txt": true}, manifestPaths(m2))
			assert.Nil(t, m2.TrackDeletes, "a version built on a plain upload records none, as before")
		})
	}
}

// uploadJSON2483 runs upload --json of src to s3://bucket/prefix with args,
// and returns the result it printed on stdout.
func uploadJSON2483(t *testing.T, e *uploadEmulator, src, prefix string, args ...string) uploadResult {
	t.Helper()
	var stdout, stderr bytes.Buffer
	c := NewUploadCmd()
	c.SetArgs(append([]string{src, "s3://" + e.bucket + "/" + prefix, "--region", testRegion, "--quiet", "--ignore-budget",
		"--json"}, args...))
	c.SetOut(&stdout)
	c.SetErr(&stderr)
	c.SilenceUsage = true
	require.NoError(t, c.Execute(), stderr.String())
	var res uploadResult
	require.NoError(t, json.Unmarshal(stdout.Bytes(), &res), "stdout is the result: %s", stdout.String())
	return res
}

// TestUpload_JSONSaysAFullVersionAndWhy pins #2483's review round 2, nit 2:
// TestSync_JSONSaysAFullVersionAndWhy for `upload --incremental`. Its JSON
// said nothing of the full version it stores in place of a chain with a
// version held rooted (#2141), but by leaving out previous_upload_id.
func TestUpload_JSONSaysAFullVersionAndWhy(t *testing.T) {
	e := newVersionedUploadEmulator(t)
	const prefix = "x"
	src := writeSourceTree(t, map[string]string{"old.txt": "cargoship-test 2483 old\n"})
	first := uploadJSON2483(t, e, src, prefix)
	assert.Empty(t, first.SyncType, "an upload without --incremental says nothing of it, as before")
	assert.Empty(t, first.FullVersionReason)
	touchFile(t, src, "mid.txt", "cargoship-test 2483 mid\n", time.Now().Add(-2*time.Hour))
	mid := uploadJSON2483(t, e, src, prefix, "--incremental", "--prev-manifest", e.prevManifestFile(t, prefix, first.UploadID))
	assert.Equal(t, manifest.SyncTypeIncremental, mid.SyncType)
	assert.Empty(t, mid.FullVersionReason)
	assert.Equal(t, first.UploadID, mid.PreviousUploadID)

	e.rootUpload(t, prefix, mid.UploadID)
	touchFile(t, src, "new.txt", "cargoship-test 2483 new\n", time.Now().Add(-time.Hour))
	full := uploadJSON2483(t, e, src, prefix, "--incremental", "--prev-manifest", e.prevManifestFile(t, prefix, mid.UploadID))
	assert.Equal(t, manifest.SyncTypeFull, full.SyncType)
	assert.Empty(t, full.PreviousUploadID, "it builds on nothing")
	assert.Contains(t, full.FullVersionReason, "upload "+mid.UploadID+",", "it names the version held rooted")
	assert.Contains(t, full.FullVersionReason, "#2141")
	assert.Contains(t, full.FullVersionReason, "dataset prune", "it says what stays as it is")
}

// TestResume_ACapAnUploadSavedIsNamedAsTheUploads pins #2483's review round
// 2: `upload --incremental --max-delete-percent` saves its cap in the upload's
// resume state (nit 1), with no cycle, and `cargoship resume` holds the files
// the upload stored to it (#2204). The refusal called it "the cap the sync ran
// with". It names the upload's flag now.
func TestResume_ACapAnUploadSavedIsNamedAsTheUploads(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	src := interruptedSource(t)
	prefix := fmt.Sprintf("resume-2483-%d", time.Now().UnixNano())
	id := fmt.Sprintf("20261216-%016x", time.Now().UnixNano())
	e.interruptedUploadWith(t, src, prefix, id, func(cfg *pipeline.PipelineConfig) { cfg.MaxDeletePercent = 40 })
	st, err := resume.LoadState(id)
	require.NoError(t, err)
	require.NotNil(t, st.Settings)
	require.Equal(t, 40, st.Settings.MaxDeletePercent, "the state saves the cap")
	require.Empty(t, st.Settings.Cycle, "an upload's state saves no cycle")

	pm, err := manifest.DownloadPartialManifestFromS3(ctx, e.s3, e.bucket, prefix, id)
	require.NoError(t, err)
	var stored []string
	for _, f := range pm.Files {
		if f.S3Key != "" {
			stored = append(stored, f.Path)
		}
	}
	require.Greater(t, len(stored), 4, "the interrupted run stored a chunk of files")
	for _, path := range stored[len(stored)/2:] { // half of them gone: over a 40% cap
		require.NoError(t, os.Remove(filepath.FromSlash(path)))
	}

	out, err := runResumeCmd(t, id)
	require.Error(t, err, out)
	t.Log(err)
	assert.Contains(t, err.Error(), "refusing to resume upload "+id+": ")
	assert.Contains(t, err.Error(), "over the 40% cap the upload ran with (upload --incremental --max-delete-percent)")
	assert.NotContains(t, err.Error(), "the sync ran with")
	assert.True(t, resume.StateExists(id), "the resume state is kept")
}
