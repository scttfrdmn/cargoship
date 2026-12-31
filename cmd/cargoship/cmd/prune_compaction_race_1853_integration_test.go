//go:build integration

package cmd

import (
	"context"
	"crypto/rand"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// compactionRaceDataset syncs two versions of 2 files of 16 KiB under prefix,
// the second changing the first change of them. Each version's files are one
// chunk of its own in one of its 4 shards, which a balance rebalances and
// vacates, as #1715's test. It returns the files as the second version holds
// them, the second version's upload ID (prune keeps and compacts it), the
// first's (prune removes it) and the dataset's ID.
func compactionRaceDataset(t *testing.T, e *uploadEmulator, prefix string, change int) (want map[string]string, kept, pruned, dataset string) {
	t.Helper()
	files := func(tag string) map[string]string {
		m := make(map[string]string, 2)
		for i := range 2 {
			b := make([]byte, 16*1024)
			_, err := rand.Read(b)
			require.NoError(t, err)
			m[fmt.Sprintf("f%03d.dat", i)] = tag + string(b)
		}
		return m
	}
	src := writeSourceTree(t, files("v1"))
	require.NoError(t, e.sync(t, src, prefix, "--shard-count", "4"))
	want = files("v2")
	for i := change; i < 2; i++ {
		rel := fmt.Sprintf("f%03d.dat", i)
		b, err := os.ReadFile(filepath.Join(src, rel))
		require.NoError(t, err)
		want[rel] = string(b)
	}
	mt := time.Now().Add(5 * time.Minute)
	for i := range change {
		rel := fmt.Sprintf("f%03d.dat", i)
		body := want[rel]
		p := filepath.Join(src, rel)
		require.NoError(t, os.WriteFile(p, []byte(body), 0o600))
		require.NoError(t, os.Chtimes(p, mt, mt))
	}
	require.NoError(t, e.sync(t, src, prefix, "--shard-count", "4"))

	vs := deletionTestVersions(t, e, prefix)
	require.Len(t, vs, 2)
	for _, v := range vs {
		if v.PreviousManifestID != "" {
			kept = v.UploadID
		} else {
			pruned = v.UploadID
		}
	}
	require.NotEmpty(t, kept, "the second version builds on the first")
	dataset, err := manifest.DatasetIDOf(t.Context(), vs[0], nil)
	require.NoError(t, err)
	return want, kept, pruned, dataset
}

// compactionHook fronts the emulator for the commands this test runs, and
// calls hook once, at the request that match picks: before the emulator gets
// it, or after it answers and before the answer goes back.
func compactionHook(t *testing.T, match func(*http.Request) bool, before bool, hook func(*http.Request)) {
	t.Helper()
	target, err := url.Parse(substrateURL)
	require.NoError(t, err)
	rp := httputil.NewSingleHostReverseProxy(target)
	var once sync.Once
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !match(r) {
			rp.ServeHTTP(w, r)
			return
		}
		if before {
			once.Do(func() { hook(r) })
			rp.ServeHTTP(w, r)
			return
		}
		rec := httptest.NewRecorder()
		rp.ServeHTTP(rec, r)
		once.Do(func() { hook(r) })
		maps.Copy(w.Header(), rec.Header())
		w.WriteHeader(rec.Code)
		_, _ = w.Write(rec.Body.Bytes())
	}))
	t.Cleanup(srv.Close)
	t.Setenv("AWS_ENDPOINT_URL", srv.URL)
}

// isBackupCopy picks the copy of a manifest to its .pre-compact.bak, which
// compaction makes after it has read the version, and before it writes.
func isBackupCopy(r *http.Request) bool {
	return r.Method == http.MethodPut && r.Header.Get("X-Amz-Copy-Source") != "" &&
		strings.HasSuffix(r.URL.Path, preCompactBackupSuffix)
}

// balanceNow runs balance --execute on the upload at prefix and id straight
// at the emulator, and returns what it printed and its error.
func (e *uploadEmulator) balanceNow(prefix, id string) (string, error) {
	m, src, err := readBalanceManifest(context.Background(), e.s3, e.kms, e.bucket, prefix, id)
	if err != nil {
		return "", err
	}
	return e.rebalanceRead(m, src, prefix, id)
}

// TestPrune_ABalanceDuringTheCompactionIsntOverwritten pins #1853: prune
// compacted a version by merging the manifests it had listed, and wrote the
// result whatever was stored by then. A balance in between, of the version
// or of a version it builds on, stored its rebalanced manifest and deleted
// the chunks it vacated, and the compacted manifest then named those chunks:
// the version's files no longer restored, and prune said it had compacted
// it. The compaction now reads the versions again with their ETags, backs up
// and writes the version's manifest only if it is the one read, and checks
// the versions it builds on again once it is stored, undoing it when one
// changed. Each way, prune fails before it deletes anything and says to run
// it again, and run again it prunes the dataset as it is.
func TestPrune_ABalanceDuringTheCompactionIsntOverwritten(t *testing.T) {
	for _, tc := range []struct {
		name     string
		ancestor bool // balance the version the compacted one builds on
		before   bool // before the backup's copy, not after it
		want     string
		cause    string // what found the change
	}{
		{name: "the version, after its backup", want: "its manifest changed while prune compacted",
			cause: "the manifest changed since it was read"},
		{name: "the version, before its backup", before: true, want: "its manifest changed while prune compacted",
			cause: "back up manifest before compaction"},
		{name: "the version it builds on", ancestor: true, want: "so the compaction is undone", cause: "is not the object read"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			prefix := "prune-race"
			change := 2
			if tc.ancestor {
				change = 1 // the compacted version names the other file's chunk in the first version
			}
			want, kept, pruned, dataset := compactionRaceDataset(t, e, prefix, change)
			balanced := kept
			if tc.ancestor {
				balanced = pruned
			}
			before := e.keys(t, prefix)

			var balanceOut string
			var balanceErr error
			compactionHook(t, isBackupCopy, tc.before, func(*http.Request) { balanceOut, balanceErr = e.balanceNow(prefix, balanced) })
			prune := func() (string, error) {
				return runOut(t, NewDatasetCmd(), "prune", "s3://"+e.bucket+"/"+prefix,
					"--dataset-id", dataset, "--keep-last", "1", "--force", "--region", testRegion)
			}
			out, err := prune()
			require.NoError(t, balanceErr, "the balance during the compaction must succeed:\n%s", balanceOut)
			require.Contains(t, balanceOut, "Deleted 1 of 1 vacated chunk(s)", "the balance must delete the chunk it vacated")
			t.Logf("prune: %v", err)

			// Every chunk the kept version's stored manifest names exists,
			// and it restores.
			e.requireChunksStored(t, prefix, kept)
			url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + kept
			restoresAll(t, url, want)

			require.Error(t, err, "the compaction a balance changed a manifest under must fail:\n%s", out)
			assert.Equal(t, ExitError, ExitCode(err), "%v", err)
			assert.Contains(t, err.Error(), tc.want)
			assert.Contains(t, err.Error(), tc.cause)
			assert.Contains(t, err.Error(), "run prune again")
			assert.Contains(t, err.Error(), "nothing deleted")
			m, err := manifest.DownloadFromS3(context.Background(), e.s3, e.bucket, prefix, kept)
			require.NoError(t, err)
			assert.Equal(t, pruned, m.PreviousManifestID, "the kept version must build on the first as before")
			after := e.keys(t, prefix)
			for _, key := range before {
				if strings.Contains(key, "/uploads/"+balanced+"/") {
					continue // the balance rewrote that version's chunks
				}
				assert.Contains(t, after, key, "a refused prune deletes nothing")
			}
			for _, key := range after {
				assert.False(t, strings.HasSuffix(key, preCompactBackupSuffix), "the backup of a compaction that isn't stored must go: %s", key)
			}

			// Run again, it prunes the dataset as it is now.
			out, err = prune()
			require.NoError(t, err, out)
			e.requireChunksStored(t, prefix, kept)
			restoresAll(t, url, want)
			for _, key := range e.keysUnder(t, prefix, pruned) {
				assert.Contains(t, key, "/shard-", "the pruned version's manifest is gone")
			}
			assert.Empty(t, e.unnamedChunks(t, prefix, kept), "every chunk left is one the kept version names")
		})
	}
}

// rebalanceRead runs balance --execute's rebalance of m, read from src, at
// the emulator, as balance does once it has read the manifest.
func (e *uploadEmulator) rebalanceRead(m *manifest.Manifest, src manifest.ManifestSource, prefix, id string) (string, error) {
	threshold, yes, tag := balanceThreshold, balanceYes, balanceTagChunks
	defer func() { balanceThreshold, balanceYes, balanceTagChunks = threshold, yes, tag }()
	balanceThreshold, balanceYes, balanceTagChunks = 2.0, true, false
	var out strings.Builder
	c := &cobra.Command{}
	c.SetIn(strings.NewReader(""))
	c.SetOut(&out)
	c.SetErr(&out)
	err := runRebalancing(context.Background(), c, m, src, e.s3, e.kms, e.bucket, prefix, id, false, nil, nil)
	return out.String(), err
}

// TestUploadDVCAuto_ABalanceBeforeTheRewriteIsntOverwritten pins #1853's
// other writer: --dvc-auto annotates the manifest the upload stored and
// stores it again, and it did whatever was stored by then. A balance of the
// upload in between stored its rebalanced manifest and deleted the chunk it
// vacated, and the annotated manifest then named that chunk: the upload's
// files no longer restored. The rewrite now reads the manifest back, and is
// stored only if that is the one the upload stored and is still there, so it
// is left as the balance stored it, and the upload says the annotations
// weren't written. Since #2213 that is exit 1, with the upload kept.
func TestUploadDVCAuto_ABalanceBeforeTheRewriteIsntOverwritten(t *testing.T) {
	for _, tc := range []struct {
		name  string
		after func(*http.Request) bool // the balance runs once this is answered
		cause string
	}{
		{name: "once the upload stores the manifest", after: isFinalManifestWrite},
		{name: "once the rewrite reads it back", after: readAfterTheFinalWrite(), cause: "the manifest changed since it was read"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			const prefix = "dvc-race"
			want := map[string]string{"dvc.yaml": "stages:\n  prepare:\n    cmd: echo prepare\n    outs:\n      - data\n"}
			for i := range 2 {
				b := make([]byte, 16*1024)
				_, err := rand.Read(b)
				require.NoError(t, err)
				want[fmt.Sprintf("data/f%d.dat", i)] = string(b)
			}
			src := writeSourceTree(t, want)

			var id, balanceOut string
			var balanceErr error
			compactionHook(t, tc.after, false, func(r *http.Request) {
				_, rest, _ := strings.Cut(r.URL.Path, "/"+prefix+"/uploads/")
				id, _, _ = strings.Cut(rest, "/")
				balanceOut, balanceErr = e.balanceNow(prefix, id)
			})
			out, err := e.upload(t, src, prefix, "--direct-upload=false", "--shard-count", "4", "--dvc-auto")
			require.Error(t, err, "#2213: a --dvc-auto step that failed exits 1:\n%s", out)
			assert.Equal(t, ExitError, ExitCode(err), "%v", err)
			require.NotEmpty(t, id, "the hook must run")
			assert.Contains(t, err.Error(), "upload "+id+" is stored", "the error names the upload it kept")
			assert.Contains(t, err.Error(), "--dvc-auto failed")
			require.NoError(t, balanceErr, "the balance before the rewrite must succeed:\n%s", balanceOut)
			require.Contains(t, balanceOut, "Deleted 1 of 1 vacated chunk(s)", "the balance must delete the chunk it vacated")

			e.requireChunksStored(t, prefix, id)
			restoresAll(t, "s3://"+e.bucket+"/"+prefix+"/uploads/"+id, want)
			assert.Contains(t, out, "DVC annotation manifest re-upload failed")
			assert.Contains(t, out, "changed after this upload stored it")
			assert.Contains(t, out, tc.cause)
			assert.NotContains(t, out, "DVC stage annotations written to manifest")
		})
	}
}

// isFinalManifestWrite picks the write of an upload's final manifest, which
// the pipeline stores only where none is (CreateOnly).
func isFinalManifestWrite(r *http.Request) bool {
	return r.Method == http.MethodPut && r.Header.Get("If-None-Match") == "*" &&
		strings.HasSuffix(r.URL.Path, "/"+manifest.ManifestFileNameGZ)
}

// readAfterTheFinalWrite picks the first read of a final manifest after its
// write: --dvc-auto's read-back.
func readAfterTheFinalWrite() func(*http.Request) bool {
	var mu sync.Mutex
	written := false
	return func(r *http.Request) bool {
		mu.Lock()
		defer mu.Unlock()
		if isFinalManifestWrite(r) {
			written = true
			return false
		}
		return written && r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/"+manifest.ManifestFileNameGZ)
	}
}

// etagStrippingProxy fronts the emulator for the commands this test runs, and
// drops the ETag from its answers to reads of a manifest, as a store or proxy
// that doesn't give one would.
func etagStrippingProxy(t *testing.T) {
	t.Helper()
	target, err := url.Parse(substrateURL)
	require.NoError(t, err)
	rp := httputil.NewSingleHostReverseProxy(target)
	rp.ModifyResponse = func(resp *http.Response) error {
		if r := resp.Request; r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/manifest") {
			resp.Header.Del("ETag")
		}
		return nil
	}
	srv := httptest.NewServer(rp)
	t.Cleanup(srv.Close)
	t.Setenv("AWS_ENDPOINT_URL", srv.URL)
}

// TestRewrites_SayWhenTheReadGaveNoETag pins #1852's first nit: a manifest
// read with no ETag leaves a rewrite nothing to condition on, so it is a
// plain one, and it said nothing. Balance and prune say so now, and go on.
func TestRewrites_SayWhenTheReadGaveNoETag(t *testing.T) {
	t.Run("balance --execute", func(t *testing.T) {
		e := newUploadEmulator(t)
		prefix, id := balanceUpload(t, e, "no-etag-balance", 2, 16*1024, 4, "STANDARD")
		etagStrippingProxy(t)
		out, err := e.balance(t, prefix, id, nil, "--execute", "--yes")
		require.NoError(t, err, out)
		assert.Contains(t, out, "Warning: S3 gave no ETag for the manifest")
		assert.Contains(t, out, "can't check that no other command")
		e.requireChunksStored(t, prefix, id)
	})
	t.Run("dataset prune", func(t *testing.T) {
		e := newUploadEmulator(t)
		const prefix = "no-etag-prune"
		want, kept, pruned, dataset := compactionRaceDataset(t, e, prefix, 1)
		etagStrippingProxy(t)
		out, err := runOut(t, NewDatasetCmd(), "prune", "s3://"+e.bucket+"/"+prefix,
			"--dataset-id", dataset, "--keep-last", "1", "--force", "--region", testRegion)
		require.NoError(t, err, out)
		assert.Contains(t, out, "Warning: S3 gave no ETag for the manifest of "+kept+", "+pruned)
		restoresAll(t, "s3://"+e.bucket+"/"+prefix+"/uploads/"+kept, want)
	})
	// #1858 review round 2: and --dvc-auto's rewrite, as they do.
	t.Run("upload --dvc-auto", func(t *testing.T) {
		e := newUploadEmulator(t)
		const prefix = "no-etag-dvc"
		want := map[string]string{"dvc.yaml": "stages:\n  prepare:\n    cmd: echo prepare\n    outs:\n      - data\n",
			"data/f0.dat": "cargoship-test 1858 dvc no etag\n"}
		src := writeSourceTree(t, want)
		etagStrippingProxy(t)
		out, err := e.upload(t, src, prefix, "--direct-upload=false", "--dvc-auto")
		require.NoError(t, err, out)
		assert.Contains(t, out, "Warning: S3 gave no ETag for the manifest s3://"+e.bucket+"/"+prefix+"/uploads/")
		assert.Contains(t, out, "so the --dvc-auto rewrite can't check that no other command")
		assert.NotContains(t, out, "DVC annotation manifest re-upload failed", "the rewrite goes on")
	})
}

// TestUndoIfAncestorChanged_SaysWhenItCantUndo pins the loud end of #1853's
// undo: a compaction whose ancestor changed after the compacted manifest was
// stored, and whose compacted manifest another command then replaced, can't
// be undone safely, since storing the version's old manifest would replace
// that command's. The error says the compacted manifest may name deleted
// objects, nothing is deleted, and where the backup to restore it from is.
func TestUndoIfAncestorChanged_SaysWhenItCantUndo(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	const prefix = "undo-fail"
	ancestor := &manifest.Manifest{Version: manifest.ManifestVersion, UploadID: "u-anc", Bucket: e.bucket, Prefix: prefix}
	require.NoError(t, ancestor.UploadToS3(ctx, e.s3, true))
	target := &manifest.Manifest{Version: manifest.ManifestVersion, UploadID: "u-tgt", Bucket: e.bucket, Prefix: prefix,
		PreviousManifestID: "u-anc"}
	original, err := target.ToJSON()
	require.NoError(t, err)
	compacted := *target
	compacted.PreviousManifestID = ""
	var sent manifest.SentObject
	require.NoError(t, compacted.UploadToS3(ctx, e.s3, true, manifest.RecordSent(&sent)))
	other := compacted
	other.SourcePath = "/cargoship-test-1853/another-command"
	require.NoError(t, other.UploadToS3(ctx, e.s3, true))

	reads := map[string]manifest.ManifestSource{"u-anc": {Bucket: e.bucket,
		Key: manifest.UploadKey(prefix, "u-anc", manifest.ManifestFileNameGZ), ETag: `"0123456789abcdef0123456789abcdef"`}}
	bakKey := sent.Key + preCompactBackupSuffix
	var warn strings.Builder
	marked := false
	err = undoIfAncestorChanged(ctx, &warn, e.s3, e.bucket, prefix, bakKey, "u-tgt", "run-1", []*manifest.Manifest{ancestor}, reads, &sent,
		original, &compacted, func() { marked = true }, manifest.StoredSSE{}, manifest.StoredSSE{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "undoing the compaction failed")
	assert.False(t, marked, "the backup, the version as it was, doesn't record a check: another prune keeps what it builds on")
	assert.Contains(t, err.Error(), "may name objects that command deleted")
	assert.Contains(t, err.Error(), "s3://"+e.bucket+"/"+bakKey)
	got, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, "u-tgt")
	require.NoError(t, err)
	assert.Equal(t, other.SourcePath, got.SourcePath, "the other command's manifest stays")
}
