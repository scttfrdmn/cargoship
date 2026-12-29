//go:build integration

package cmd

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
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
//
// Round 3: the record lists that root itself, before the deletion and after
// it, and counts all of it as V's (wholeCleanedRoot). A listing S3 denies
// the delete before it asks is said, and the record's own decides: with S3
// letting it through, the entry stays open on what is there.
//
// Round 4: the root is bound only where V may have stored there. With S3
// denying the listing before the prompt, nothing says so, as the chunked
// manifest records nothing there: the record closes V's entry as v0.54.0
// did, which is the residual a role denied listing x/y keeps. And a root
// that holds an object named like a manifest of V at x/y names the
// reconcile that judges it there and the close by hand.
func TestDelete_AChunkedManifestOverACleanedDirectUploadKeepsItsFilesBilled(t *testing.T) {
	for i, tc := range []struct {
		name, plant                                string
		denied, deniedOnce, failedOnce, flat, real bool
	}{
		{name: "the root listed"},
		// #2782 review, 1: v0.31.0 to v0.43.x stored a direct upload's
		// files in its root there, with no files/, which the record didn't
		// count, so it closed the entry whole.
		{name: "the root of the v0.31.0 to v0.43.x layout", flat: true},
		{name: "S3 denying the root's listing", denied: true},
		// Round 2: the record's own listing, after the delete, found the
		// root of that layout, which it binds files/ of alone, empty, and
		// closed the entry whole. Round 3: it counts what it lists there.
		{name: "S3 denying the root's first listing alone", deniedOnce: true, flat: true},
		// Round 5, 1: the residual is a denial's alone. A listing that
		// failed otherwise, as on a 503, a throttle or a timeout, says
		// nothing of whether the upload stored there, so the root is bound
		// whole and said, where it was left unbound and unsaid, and the
		// record closed the entry whole while the files stay billed.
		{name: "S3 failing the root's first listing with a 503", failedOnce: true},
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
			if tc.failedOnce {
				listingFailsOnce2782(t, root, http.StatusServiceUnavailable, "ServiceUnavailable")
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
				// Round 4, the residual: the chunked manifest records nothing
				// there, and the listing before the prompt found nothing, so
				// nothing says V stored there. The root isn't bound, and the
				// record closes V's entry whole, as v0.54.0 did, while V's
				// files stay billed. Bound, every delete under x//y by a role
				// whose s3:ListBucket covers x//y/* alone went unrecorded.
				assert.NotContains(t, out, "Not looked at:    s3://"+e.bucket+"/"+root)
				assert.NotContains(t, out, "The budget store doesn't record this deletion")
				require.Len(t, entries[0].Closes, 1)
				assert.True(t, entries[0].Closes[0].Whole, "%+v", entries[0].Closes[0])
				assert.Empty(t, openEntriesOf(t, id))
				return
			}
			if tc.failedOnce {
				assert.Contains(t, out, "Not looked at:    s3://"+e.bucket+"/"+root+", ")
				assert.Contains(t, out, "stored its files: listing it failed (")
				assert.Contains(t, out, "api error ServiceUnavailable")
				assert.NotContains(t, out, "The budget store doesn't record this deletion")
				for _, c := range entries[0].Closes {
					assert.False(t, c.Whole, "what V's root holds is still stored: %+v", c)
				}
				assert.Len(t, openEntriesOf(t, id), 1, "and accrues")
				return
			}
			assert.Contains(t, out, fmt.Sprintf("Not deleted:      %d object(s) under s3://%s/%s", len(files), e.bucket, root))
			assert.Contains(t, out, "this upload's budget entry stays open on them until they are gone")
			for _, k := range files {
				assert.Contains(t, out, "     - s3://"+e.bucket+"/"+k+"\n")
			}
			// Round 4: a root that holds an object named like a manifest of
			// the upload at the prefix cleaned names the reconcile that judges
			// it there and the close by hand, as scuttle does (#2804): until
			// one runs, the entry counts it, and so may that upload's.
			cleanedAt := "s3://" + e.bucket + "/" + top + "/y"
			named := []string{
				fmt.Sprintf("It holds an object named like a manifest of upload %q stored at %s, so they may be that upload's",
					id, cleanedAt),
				"If they are a copy of the upload, cargoship budget reconcile --location " + cleanedAt + " --apply finds it there.",
				"both entries bill it until that run, which closes this one",
				"Or close this one by hand: cargoship budget entry close PROJECT --upload " + id + " --location s3://" +
					e.bucket + "/" + prefix + ` --class CLASS --at TIME --note "WHY" --apply.`,
			}
			for _, n := range named {
				if tc.real || tc.plant != "" {
					assert.Contains(t, out, n)
				} else {
					assert.NotContains(t, out, n)
				}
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
// made once the keys the delete takes are final now, and the entry stays
// open on it. Round 5, 2: it is named once, as Kept, where it was named as
// Not deleted too.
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
	assert.NotContains(t, out, "Not deleted:", "what it keeps is named once, as Kept")
	assert.Equal(t, 2, strings.Count(out, "     - "+kept+"\n"), "once in each summary, the one before the prompt and the one after")
	// #2988 review, round 5: marked, as it may be this upload's, so the
	// advice on a left reservation stops at it.
	assert.Contains(t, out, "\n⚠️ Kept:             1 object(s) at the keys an earlier release read or stored these objects at")
	entries := accrualEntryOf(t, id)
	require.Len(t, entries, 1)
	for _, c := range entries[0].Closes {
		assert.False(t, c.Whole, "the object kept is still stored: %+v", c)
	}
	assert.Len(t, openEntriesOf(t, id), 1, "and accrues")
}

// listingDeniedOnce2782 points the commands at a proxy of the emulator
// that denies the first listing of root, as S3 may deny one and not the
// next, and lets every later one through (listingFailsOnce2782).
func listingDeniedOnce2782(t *testing.T, root string) {
	t.Helper()
	listingFailsOnce2782(t, root, http.StatusForbidden, "AccessDenied")
}

// listingFailsOnce2782 points the commands at a proxy of the emulator that
// fails the first ListObjectsV2 of exactly root (#2782 review, round 5, 4),
// with status and code, at every attempt the SDK makes of it, by its
// invocation ID, so that a 503 its retries would take fails the call. It
// lets every other listing through, a later one of root too.
func listingFailsOnce2782(t *testing.T, root string, status int, code string) {
	t.Helper()
	target, err := url.Parse(substrateURL)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(target)
	var (
		mu     sync.Mutex
		failed string // the invocation failed
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if r.Method == http.MethodGet && q.Get("list-type") == "2" && q.Get("prefix") == root {
			id := r.Header.Get("Amz-Sdk-Invocation-Id")
			mu.Lock()
			if failed == "" {
				failed = id
			}
			fail := id == failed
			mu.Unlock()
			if fail {
				w.Header().Set("Content-Type", "application/xml")
				w.WriteHeader(status)
				_, _ = fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>%s</Code><Message>%s</Message></Error>`,
					code, http.StatusText(status))
				return
			}
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	useEndpoint(t, srv.URL)
}

// TestDelete_TheCleanedRootCountsWholeOnEveryPath pins the #2782 review,
// round 3. A direct upload V under x//y before #2052 stored its files under
// the prefix cleaned, x/y/uploads/V/files/, or, of v0.31.0 to v0.43.x, in
// x/y/uploads/V/ itself. The budget store's record of a delete counted what
// is there only as the manifest it read bound it: a planted direct manifest
// recording one of V's files in the root had it count that one alone, and
// the rest went unsaid; an interrupted upload whose partial manifest names a
// chunk had it count none; and an object stored there once the delete had
// listed the root was counted for none. Each found nothing of V left, and
// closed V's entry whole while the root holds objects, billed. On every
// path the record lists that root itself, before the deletion and after
// it, and counts all of it as V's, so the entry stays open on what is left.
func TestDelete_TheCleanedRootCountsWholeOnEveryPath(t *testing.T) {
	for i, tc := range []struct {
		name                       string
		oneFile, interrupted, late bool
	}{
		{name: "a direct manifest recording one of its files there", oneFile: true},
		{name: "an interrupted upload whose partial manifest names a chunk", interrupted: true},
		{name: "an object stored there once the delete has listed it", late: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			e := newUploadEmulator(t)
			deletionStore(t)
			top := fmt.Sprintf("delete-2782r3-%d-%d", i, time.Now().UnixNano())
			prefix := top + "//y"
			src := writeSourceTree(t, files2052)
			id := e.uploadedIDWith(t, src, prefix, "--force-direct-upload", "--project", "p")
			e.asBeforeTheFix2052(t, prefix, id)
			root := manifest.UploadKey(top+"/y", id, "")
			files := e.keys(t, strings.TrimSuffix(root, "/"))
			require.Len(t, files, len(files2052))
			at := "s3://" + e.bucket + "/" + prefix + "/uploads/" + id
			left := files
			stored := func() error { return nil }
			switch {
			case tc.oneFile:
				// Of the v0.31.0 to v0.43.x layout, the files in the root,
				// outside files/, which no rule of a resume's sweep counts.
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
				files = e.keys(t, strings.TrimSuffix(root, "/"))
				m.Version, m.Files = "2.2", m.Files[:1]
				m.TotalFiles, m.TotalBytes = 1, m.Files[0].Size
				require.NoError(t, m.UploadToS3(ctx, e.s3, true))
				left = slices.DeleteFunc(slices.Clone(files), func(k string) bool { return k == m.Files[0].S3Key })
				require.Len(t, left, len(files)-1, "the manifest records one of them")
			case tc.interrupted:
				e.chunkedOver2688(t, src, prefix, id, top+"/scratch")
				at = e.interruptUpload(t, prefix, id)
				staleListing(t, nil)
			case tc.late:
				late := root + "late.txt"
				stored = storedOnDelete2782(t, e, late)
				left = []string{late}
			}

			out, err := runOut(t, NewDeleteCmd(), at, "--region", testRegion, "--yes")
			require.NoError(t, err, out)
			t.Log(out)
			require.NoError(t, stored())
			assert.Equal(t, left, e.keys(t, strings.TrimSuffix(root, "/")), "what the delete doesn't take there is left")
			if !tc.late {
				assert.Contains(t, out, fmt.Sprintf("Not deleted:      %d object(s) under s3://%s/%s", len(left), e.bucket, root))
				for _, k := range left {
					assert.Contains(t, out, "     - s3://"+e.bucket+"/"+k+"\n")
				}
			}
			entries := accrualEntryOf(t, id)
			require.Len(t, entries, 1)
			for _, c := range entries[0].Closes {
				assert.False(t, c.Whole, "what V's root there holds is still stored: %+v", c)
			}
			assert.Len(t, openEntriesOf(t, id), 1, "and accrues")
		})
	}
}

// TestDelete_TheCleanedRootIsBoundOnlyWhereTheUploadMayHaveStoredThere pins
// the #2782 review, round 4. Round 3 bound the upload's root under the
// prefix cleaned, x/y/uploads/<id>/ under x//y, whole on every path, so the
// budget store's record listed it for every delete under such a prefix. A
// role whose s3:ListBucket covers only x//y/* is denied that listing, so
// each such delete went unrecorded, with "Not looked at:" said of a root
// the upload never stored in: a chunked upload of today too, whose close
// v0.54.0 recorded. The root is bound whole now only where the upload may
// have stored there: the manifest read records files of it there, or the
// listing before the prompt found objects there. (A direct upload before
// #2052, whose manifest records its files there, isn't deleted at all by
// such a role: delete refuses when it can't list them.)
func TestDelete_TheCleanedRootIsBoundOnlyWhereTheUploadMayHaveStoredThere(t *testing.T) {
	e := newUploadEmulator(t)
	deletionStore(t)
	top := fmt.Sprintf("delete-2782r4-%d", time.Now().UnixNano())
	prefix := top + "//y"
	src := writeSourceTree(t, files2052)
	id := e.uploadedIDWith(t, src, prefix, "--direct-upload=false", "--project", "p")
	root := manifest.UploadKey(top+"/y", id, "")
	listingProxy2126(t, top+"/y/") // a role whose s3:ListBucket covers x//y/* alone

	out, err := runOut(t, NewDeleteCmd(), "s3://"+e.bucket+"/"+prefix+"/uploads/"+id, "--region", testRegion, "--yes")
	require.NoError(t, err, out)
	t.Log(out)
	assert.Contains(t, out, "Deletion complete!")
	assert.NotContains(t, out, root, "nothing is said of a root the upload never stored in")
	assert.NotContains(t, out, "The budget store doesn't record this deletion")
	entries := accrualEntryOf(t, id)
	require.Len(t, entries, 1)
	require.Len(t, entries[0].Closes, 1, "the record closes the entry, as v0.54.0 did")
	assert.True(t, entries[0].Closes[0].Whole, "%+v", entries[0].Closes[0])
	assert.Empty(t, openEntriesOf(t, id))
}

// storedOnDelete2782 points the commands at a proxy of the emulator that,
// at the first DeleteObjects, stores key in e before it forwards it, as a
// writer may once a delete has listed what it deletes. It returns what
// storing it returned, or an error when no DeleteObjects came.
func storedOnDelete2782(t *testing.T, e *uploadEmulator, key string) func() error {
	t.Helper()
	target, err := url.Parse(substrateURL)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(target)
	var seen atomic.Bool
	errs := make(chan error, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Query().Has("delete") && seen.CompareAndSwap(false, true) {
			_, err := e.s3.PutObject(r.Context(), &s3.PutObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(key),
				Body: strings.NewReader("cargoship-test 2782 late\n")})
			errs <- err
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	useEndpoint(t, srv.URL)
	return func() error {
		select {
		case err := <-errs:
			return err
		default:
			return errors.New("no DeleteObjects came")
		}
	}
}
