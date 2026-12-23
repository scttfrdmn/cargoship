//go:build integration

package cmd

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// chunkedOver2688 replaces the manifest of upload id under prefix with a
// chunked one, as anyone who may PutObject under the prefix can: that of a
// chunked upload of src to another prefix, under scratch, recording id, its
// chunks stored again in id's root under prefix. It returns the keys of the
// chunks it stored there.
func (e *uploadEmulator) chunkedOver2688(t *testing.T, src, prefix, id, scratch string) []string {
	t.Helper()
	out, err := runOut(t, NewUploadCmd(), src, "s3://"+e.bucket+"/"+scratch, "--region", testRegion, "--ignore-budget",
		"--direct-upload=false")
	require.NoError(t, err, out)
	ms := e.manifestsUnder(t, scratch)
	require.Len(t, ms, 1)
	m := ms[0]
	require.NotEmpty(t, m.Chunks)
	from := m.UploadID
	var stored []string
	for i := range m.Chunks {
		c := &m.Chunks[i]
		_, rest, ok := strings.Cut(c.S3Key, "uploads/"+from+"/")
		require.True(t, ok, "chunk key %q", c.S3Key)
		body := e.object(t, manifest.UploadKey(scratch, from, rest))
		to := manifest.UploadKey(prefix, id, rest)
		e.putObject(t, to, string(body))
		stored = append(stored, to)
		c.S3Key = strings.Replace(c.S3Key, from, id, 1)
		if strings.HasPrefix(c.S3Key, scratch+"/") {
			c.S3Key = prefix + strings.TrimPrefix(c.S3Key, scratch)
		}
	}
	for i := range m.Shards {
		m.Shards[i].Prefix = manifest.UploadKey(prefix, id, fmt.Sprintf("shard-%d", m.Shards[i].ID))
		for j, k := range m.Shards[i].ChunkKeys {
			m.Shards[i].ChunkKeys[j] = strings.Replace(k, from, id, 1)
		}
	}
	m.UploadID, m.DatasetID, m.Prefix = id, id, prefix
	require.NoError(t, m.UploadToS3(context.Background(), e.s3, true))
	return stored
}

// TestDelete_AChunkedManifestOverACleanedDirectUploadKeepsItsFilesBilled pins
// #2688. A direct upload V under x//y before #2052 stored its files under the
// prefix as path.Join cleaned it, at x/y/uploads/V/files/. Its manifest
// replaced with a chunked one that names a chunk it stores in V's root,
// delete looked under x/y/uploads/V/ only for the files a direct manifest
// records there (uploadCleanedCopies, cleanedFilesOf): it deleted the
// manifest and the chunk, said "Deletion complete!", and the budget store's
// record found nothing of V left, so it closed V's accrual entry whole,
// while V's files stay stored and billed, named by no manifest. delete
// lists that root whatever the manifest records now. It names what is there
// as not deleted, and the record counts it left, so the entry stays open as
// it is, nothing of what it measures deleted. Where S3 denies listing that
// root, delete says what it can't tell, and the record leaves the entry
// open as it is.
//
// #2782 review, round 2: no manifest in the root excuses it, however it
// reads. Each trust decision the rounds before made was beaten (a name, a
// minimal {upload_id, prefix}), and rejected genuine ones it couldn't read.
// So what the root holds counts on V's entry whatever manifest is there,
// one of the upload at the prefix cleaned too, which errs high. And a root
// whose listing S3 denied before the delete leaves V out of the record,
// though S3 lets the record's own listing after it through.
func TestDelete_AChunkedManifestOverACleanedDirectUploadKeepsItsFilesBilled(t *testing.T) {
	for i, tc := range []struct {
		name, plant                    string
		denied, deniedOnce, flat, real bool
	}{
		{name: "the root listed"},
		// #2782 review, 1: v0.31.0 to v0.43.x stored a direct upload's
		// files in its root there, with no files/, which the record didn't
		// count, so it closed the entry whole.
		{name: "the root of the v0.31.0 to v0.43.x layout", flat: true},
		{name: "S3 denying the root's listing", denied: true},
		// Round 2: the record's own listing, after the delete, found the
		// root of that layout, which it binds files/ of alone, empty, and
		// closed the entry whole.
		{name: "S3 denying the root's first listing alone", deniedOnce: true, flat: true},
		// Round 2: the manifest of an upload at the prefix cleaned keeps
		// V's entry open on what the root holds too, which errs high.
		{name: "the root holding an upload's manifest at the prefix cleaned", real: true},
		// #2782 review, 2: an object named like a manifest is none: anyone
		// who may PutObject there can store one.
		{name: "the root holding an object named like a manifest", plant: "{}"},
		// Round 2: nor is one that records the upload's ID and the prefix
		// cleaned, and nothing else.
		{name: "the root holding a manifest of the upload's ID and the prefix cleaned alone",
			plant: `{"upload_id":"{ID}","prefix":"{PREFIX}"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			deletionStore(t)
			top := fmt.Sprintf("delete-2688-%d-%d", i, time.Now().UnixNano())
			prefix := top + "//y"
			src := writeSourceTree(t, files2052)
			id := e.uploadedIDWith(t, src, prefix, "--force-direct-upload", "--project", "p")
			e.asBeforeTheFix2052(t, prefix, id)
			root := manifest.UploadKey(top+"/y", id, "")
			files := e.keys(t, strings.TrimSuffix(root, "/"))
			require.NotEmpty(t, files)
			if tc.flat {
				for _, k := range files {
					e.putObject(t, root+strings.TrimPrefix(k, root+"files/"), string(e.object(t, k)))
					e.deleteKeys(t, k)
				}
				files = e.keys(t, strings.TrimSuffix(root, "/"))
				require.Len(t, files, len(files2052))
				require.NotContains(t, files[0], "/files/")
			}
			chunks := e.chunkedOver2688(t, src, prefix, id, top+"/scratch")
			if tc.real {
				held := &manifest.Manifest{Version: manifest.ManifestVersion, UploadID: id, DatasetID: id, Prefix: top + "/y",
					Bucket: e.bucket, CreatedAt: time.Now()}
				require.NoError(t, held.UploadToS3(context.Background(), e.s3, true))
				files = e.keys(t, strings.TrimSuffix(root, "/"))
				require.Len(t, files, len(files2052)+1)
			}
			if tc.plant != "" {
				e.putObject(t, root+manifest.ManifestFileName, strings.NewReplacer("{ID}", id, "{PREFIX}", top+"/y").Replace(tc.plant))
				files = e.keys(t, strings.TrimSuffix(root, "/"))
				require.Len(t, files, len(files2052)+1)
			}
			if tc.denied {
				listingProxy2126(t, root)
			}
			if tc.deniedOnce {
				listingDeniedOnce2782(t, root)
			}

			out, err := runOut(t, NewDeleteCmd(), "s3://"+e.bucket+"/"+prefix+"/uploads/"+id, "--region", testRegion, "--yes")
			require.NoError(t, err, out)
			t.Log(out)
			for _, k := range chunks {
				assert.NotContains(t, e.keys(t, top), k, "the planted chunk is deleted")
			}
			assert.Equal(t, files, e.keys(t, strings.TrimSuffix(root, "/")), "what the root holds is left where it is")
			assert.NotContains(t, out, "remove them by hand", "what is there may be another upload's")
			entries := accrualEntryOf(t, id)
			require.Len(t, entries, 1)
			if tc.denied || tc.deniedOnce {
				assert.Contains(t, out, "Not looked at:    s3://"+e.bucket+"/"+root+", where a direct upload")
				assert.Contains(t, out, "S3 denied listing it")
				assert.Contains(t, out, "The budget store doesn't record this deletion of upload \""+id+"\"")
				assert.Empty(t, entries[0].Closes, "the record leaves the entry open as it is")
				assert.Len(t, openEntriesOf(t, id), 1)
				return
			}
			assert.Contains(t, out, fmt.Sprintf("Not deleted:      %d object(s) under s3://%s/%s", len(files), e.bucket, root))
			assert.Contains(t, out, "this upload's budget entry stays open on them until they are gone")
			for _, k := range files {
				assert.Contains(t, out, "     - s3://"+e.bucket+"/"+k+"\n")
			}
			// Nothing of what V's entry measures was deleted: what is left is
			// that, or more, so the entry stays open as it is.
			for _, c := range entries[0].Closes {
				assert.False(t, c.Whole, "what V's root holds is still stored: %+v", c)
			}
			assert.Len(t, openEntriesOf(t, id), 1, "and accrue")
		})
	}
}

// TestDelete_AnObjectKeptInTheCleanedRootCountsOnTheEntry pins the #2782
// review, round 2. A direct upload V under x//y of the v0.31.0 to v0.43.x
// layout stored its files directly in its root under the prefix cleaned,
// x/y/uploads/V/, one of them at shard-1/k.txt, shaped like a chunk. Its
// manifest records that key, so the record binds none of V's files there
// (cleanedFilesOf), and delete lists the root (#2688). It keeps the object
// shaped like a chunk, which may be an upload's own (deletablePriors), and
// deletes the rest. The listing was made before deletablePriors kept it,
// and left out each key the delete looked at, so it said nothing of it, and
// the record closed V's entry whole while it stays billed. The listing is
// made once the keys the delete takes are final now, so it names it, and the
// entry stays open on it.
func TestDelete_AnObjectKeptInTheCleanedRootCountsOnTheEntry(t *testing.T) {
	ctx := context.Background()
	e := newUploadEmulator(t)
	deletionStore(t)
	top := fmt.Sprintf("delete-2782-kept-%d", time.Now().UnixNano())
	prefix := top + "//y"
	tree := maps.Clone(files2052)
	tree["shard-1/k.txt"] = "cargoship-test 2782 k\n"
	src := writeSourceTree(t, tree)
	id := e.uploadedIDWith(t, src, prefix, "--force-direct-upload", "--project", "p")
	e.asBeforeTheFix2052(t, prefix, id)
	root := manifest.UploadKey(top+"/y", id, "")
	m, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, id)
	require.NoError(t, err)
	for i := range m.Files {
		f := &m.Files[i]
		to := root + strings.TrimPrefix(f.S3Key, root+"files/")
		require.NotEqual(t, f.S3Key, to, "%s isn't in files/", f.S3Key)
		e.putObject(t, to, string(e.object(t, f.S3Key)))
		e.deleteKeys(t, f.S3Key)
		f.S3Key = to
	}
	m.Version = "2.2"
	require.NoError(t, m.UploadToS3(ctx, e.s3, true))
	kept := root + "shard-1/k.txt"
	require.Contains(t, e.keys(t, strings.TrimSuffix(root, "/")), kept)

	out, err := runOut(t, NewDeleteCmd(), "s3://"+e.bucket+"/"+prefix+"/uploads/"+id, "--region", testRegion, "--yes")
	require.NoError(t, err, out)
	t.Log(out)
	require.Equal(t, []string{kept}, e.keys(t, strings.TrimSuffix(root, "/")), "the object shaped like a chunk is kept")
	assert.Contains(t, out, fmt.Sprintf("Not deleted:      1 object(s) under s3://%s/%s", e.bucket, root))
	assert.Contains(t, out, "     - s3://"+e.bucket+"/"+kept+"\n")
	entries := accrualEntryOf(t, id)
	require.Len(t, entries, 1)
	for _, c := range entries[0].Closes {
		assert.False(t, c.Whole, "the object kept is still stored: %+v", c)
	}
	assert.Len(t, openEntriesOf(t, id), 1, "and accrues")
}

// listingDeniedOnce2782 points the commands at a proxy of the emulator
// that denies the first listing under deny, as S3 may deny one and not the
// next, and lets every later one through.
func listingDeniedOnce2782(t *testing.T, deny string) {
	t.Helper()
	target, err := url.Parse(substrateURL)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(target)
	var denied atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if r.Method == http.MethodGet && q.Get("list-type") == "2" && strings.HasPrefix(q.Get("prefix"), deny) &&
			denied.CompareAndSwap(false, true) {
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusForbidden)
			_, _ = fmt.Fprint(w, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>AccessDenied</Code><Message>Access Denied</Message></Error>`)
			return
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	useEndpoint(t, srv.URL)
}
