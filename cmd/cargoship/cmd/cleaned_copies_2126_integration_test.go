//go:build integration

package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/lifecycle"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// files2126 is the source the #2126 pins upload: two files, and one under a
// source directory named uploads/, whose key holds an upload root below the
// upload's own.
var files2126 = map[string]string{
	"a.txt":                 "cargoship-test 2126 a\n",
	"b.txt":                 "cargoship-test 2126 b\n",
	"wp/uploads/2024/c.txt": "cargoship-test 2126 c\n",
}

// versioned2126 turns versioning on in e's bucket. The #2126 pins hold the
// keys x//j/k and x/j/k at once. Before v0.136.0, Substrate deleted both
// when one was deleted in an unversioned bucket, and in a versioned one kept
// each key's existence, tags and delete marker apart but held one body for
// the two (#2142). So the pins run versioned, and each copy is stored with
// its file's body, as a stopped run stored it. Substrate keeps the two apart
// in either now, as S3 does.
func (e *uploadEmulator) versioned2126(t *testing.T) {
	t.Helper()
	_, err := e.s3.PutBucketVersioning(context.Background(), &s3.PutBucketVersioningInput{Bucket: aws.String(e.bucket),
		VersioningConfiguration: &s3types.VersioningConfiguration{Status: s3types.BucketVersioningStatusEnabled}})
	require.NoError(t, err)
}

// stored2126 reports whether a HEAD of key finds an object.
func (e *uploadEmulator) stored2126(t *testing.T, key string) bool {
	t.Helper()
	_, err := e.s3.HeadObject(context.Background(), &s3.HeadObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(key)})
	if manifest.IsNotFound(err) {
		return false
	}
	require.NoError(t, err, "HEAD %s", key)
	return true
}

// cleanedCopies2126 stores, in the files/ root of upload id under parent/j,
// the prefix parent//j as path.Join cleaned it, what a direct run of id
// before #2052 that stopped before its first partial-manifest save left
// there, each file with its body: a copy of a.txt and of b.txt, files a
// resume then stored again under parent//j (copies); one of
// wp/uploads/2024/c.txt, which is in an upload root below id's, and gone.txt,
// a file the source no longer has, which is a copy of none of the upload's
// files (kept). Each key is HEADed back, with its file's.
func (e *uploadEmulator) cleanedCopies2126(t *testing.T, parent, id string) (copies, kept []string) {
	t.Helper()
	root := parent + "/j/uploads/" + id + "/files/"
	bodies := map[string]string{"gone.txt": "cargoship-test 2126 gone\n"}
	for rel, body := range files2126 {
		bodies[rel] = body
	}
	for rel, body := range bodies {
		_, err := e.s3.PutObject(context.Background(), &s3.PutObjectInput{Bucket: aws.String(e.bucket),
			Key: aws.String(root + rel), Body: bytes.NewReader([]byte(body))})
		require.NoError(t, err)
		require.True(t, e.stored2126(t, root+rel))
	}
	for rel := range files2126 {
		require.True(t, e.stored2126(t, parent+"//j/uploads/"+id+"/files/"+rel), "%s is stored as typed", rel)
	}
	return []string{root + "a.txt", root + "b.txt"}, []string{root + "wp/uploads/2024/c.txt", root + "gone.txt"}
}

// TestDelete_RemovesTheCopiesAStoppedRunLeftUnderThePrefixCleaned pins
// #2126 for `cargoship delete`. A resume with #2052 of a direct upload under
// x//j that a run before it stopped before its first partial-manifest save
// stores each file again at x//j/uploads/<id>/files/, and keeps the stopped
// run's copy at x/j/uploads/<id>/files/ (#2125): a store can hold the two
// keys as one object. The manifest records the file as typed, so nothing
// named the copy, and delete left it, billed. Delete removes every file of
// the upload, so it deletes each copy of one there too, under #2088 review
// H1's binding: not when an upload's manifest is stored in a root it is in.
// A copy in an upload root below the upload's (#2125 review B1′) is kept and
// named; an object there that is a copy of none of the upload's files isn't
// deleted, and is named as left there (the #2782 review, round 3).
func TestDelete_RemovesTheCopiesAStoppedRunLeftUnderThePrefixCleaned(t *testing.T) {
	for i, tc := range []struct {
		name     string
		manifest bool // an upload's manifest is stored in the root the copies are in
	}{
		{name: "no manifest in their root"},
		{name: "a manifest in their root", manifest: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			e.versioned2126(t)
			parent := fmt.Sprintf("delete-cleaned-2126-%d-%d", i, time.Now().UnixNano())
			prefix := parent + "//j"
			src := writeSourceTree(t, files2126)
			id := e.uploadedIDWith(t, src, prefix, "--force-direct-upload")
			copies, kept := e.cleanedCopies2126(t, parent, id)
			if tc.manifest {
				// manifest.json: the upload's own is manifest.json.gz, whose
				// body the emulator holds for this key too.
				e.putObject(t, parent+"/j/uploads/"+id+"/"+manifest.ManifestFileName, "cargoship-test 2126")
				kept = append(kept, copies...)
			}
			stored := len(e.keys(t, prefix)) // the files and the manifest objects as typed
			url := "s3://" + e.bucket + "/" + prefix + "/uploads/" + id

			out, err := runOut(t, NewDeleteCmd(), url, "--region", testRegion, "--dry-run")
			require.NoError(t, err, out)
			for _, k := range append(copies, kept...) {
				require.True(t, e.stored2126(t, k), "a dry run deletes nothing")
			}
			if !tc.manifest {
				for _, k := range copies {
					assert.Contains(t, out, "s3://"+e.bucket+"/"+k, "the dry run names the copy")
				}
				// #2147 review, nit: as what is to go, not what went.
				assert.Contains(t, out, "to be deleted with it\n", "the dry run says the copies are to go")
			}
			assert.Contains(t, out, "s3://"+e.bucket+"/"+kept[0], "and the copy it keeps")
			assert.Contains(t, out, "     - s3://"+e.bucket+"/"+kept[1]+"\n", "and what it leaves there that is no copy (#2782 review, round 3)")

			out, err = runOut(t, NewDeleteCmd(), url, "--region", testRegion, "--yes")
			require.NoError(t, err, out)
			t.Log(out)
			for rel := range files2126 {
				assert.False(t, e.stored2126(t, prefix+"/uploads/"+id+"/files/"+rel), "%s is deleted", rel)
			}
			for _, k := range copies {
				assert.Equal(t, tc.manifest, e.stored2126(t, k), "%s is deleted unless an upload's manifest is in its root", k)
			}
			for _, k := range kept {
				assert.True(t, e.stored2126(t, k), "%s is kept", k)
			}
			if tc.manifest {
				assert.Contains(t, out, "an upload's manifest is stored", "delete says why it keeps the copies")
				return
			}
			assert.Contains(t, out, fmt.Sprintf("Objects deleted:  %d objects", stored+len(copies)), "and counts the copies")
			assert.Contains(t, out, "in an upload root below this upload's", "delete says why it keeps the nested copy")
		})
	}
}

// TestPrune_RemovesTheCopiesAStoppedRunLeftOfThePrunedVersionsFiles is the
// delete pin's for dataset prune. v1 is the resumed upload; v2 stores a.txt
// again and reads v1's b.txt. Pruning v1 deletes its a.txt, and the stopped
// run's copy of it, which nothing named. It keeps v1's b.txt, which v2
// reads, and the copy of b.txt too: on a store that holds the two keys as
// one object, deleting it would lose v2's b.txt. #2783: and it names what
// it leaves in v1's root there, that copy among them, as Not deleted, which
// the record counts on v1's entry.
func TestPrune_RemovesTheCopiesAStoppedRunLeftOfThePrunedVersionsFiles(t *testing.T) {
	e := newUploadEmulator(t)
	e.versioned2126(t)
	ctx := context.Background()
	parent := fmt.Sprintf("prune-cleaned-2126-%d", time.Now().UnixNano())
	prefix := parent + "//j"
	src := writeSourceTree(t, files2126)
	v1 := e.uploadedIDWith(t, src, prefix, "--force-direct-upload")
	copies, kept := e.cleanedCopies2126(t, parent, v1)
	touchFile(t, src, "a.txt", "cargoship-test 2126 a, v2\n", time.Now().Add(time.Minute))
	out, err := e.upload(t, src, prefix, "--force-direct-upload", "--incremental", "--prev-manifest",
		e.prevManifestFile(t, prefix, v1))
	require.NoError(t, err, out)
	v2 := e.newUploadID(t, prefix, v1)
	m1, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, v1)
	require.NoError(t, err)
	ds, err := manifest.DatasetIDOf(ctx, m1, nil)
	require.NoError(t, err)
	args := []string{"prune", "s3://" + e.bucket + "/" + prefix, "--dataset-id", ds, "--keep-last", "1", "--region", testRegion}

	out, err = runOut(t, NewDatasetCmd(), append(args, "--dry-run")...)
	require.NoError(t, err, out)
	assert.Contains(t, out, "s3://"+e.bucket+"/"+copies[0], "the dry run names the copy")
	assert.Contains(t, out, "to be deleted with them\n", "as what is to go (#2147 review, nit)")
	_, toGo, _ := strings.Cut(out, "to be deleted with them\n")
	toGo, _, _ = strings.Cut(toGo, "Not deleted:")
	assert.NotContains(t, toGo, copies[1], "of a file the kept version reads, it keeps the copy")
	assert.Contains(t, out, "     - s3://"+e.bucket+"/"+copies[1]+"\n", "and names it as left there (#2783)")
	require.True(t, e.stored2126(t, copies[0]), "a dry run deletes nothing")

	out, err = runOut(t, NewDatasetCmd(), append(args, "--force")...)
	require.NoError(t, err, out)
	t.Log(out)
	assert.False(t, e.stored2126(t, prefix+"/uploads/"+v1+"/files/a.txt"), "v1's a.txt is pruned")
	assert.False(t, e.stored2126(t, copies[0]), "and the copy of it")
	for _, k := range append([]string{prefix + "/uploads/" + v1 + "/files/b.txt", copies[1]}, kept...) {
		assert.True(t, e.stored2126(t, k), "%s is kept", k)
	}
	want := map[string]string{"a.txt": "cargoship-test 2126 a, v2\n"}
	for rel, body := range files2126 {
		if rel != "a.txt" {
			want[rel] = body
		}
	}
	assert.Equal(t, want, restoredTree(t, e, prefix, v2), "v2 restores the source")
}

// TestTagExisting_TagsTheCopiesAStoppedRunLeftUnderThePrefixCleaned is the
// delete pin's for `lifecycle tag-existing`: it tags the copies as it tags
// the files they copy, so a lifecycle rule that covers them tiers them as it
// tiers the files. It left them untagged, in the class they were stored in.
// --json counts them apart from the files, in fields of their own (#2147
// review, L2), and names those it keeps.
//
// The #2777 review, round 7, finding 1: a copy is in the upload's root under
// the prefix cleaned, which a direct upload to that prefix still storing
// shares, before it saves a manifest, and a manifest planted under the
// prefix as typed can claim its ID. So one in a root that holds no manifest
// is tagged only with --allow-outside-objects, and fails the run without
// it, named in kept_objects. Round 8, finding 2: one in a root that holds a
// manifest is kept, flag or not, named in kept_cleaned_copies, and fails
// nothing, as on main. So is the copy nested in an upload root below the
// upload's own there, which is never tagged.
func TestTagExisting_TagsTheCopiesAStoppedRunLeftUnderThePrefixCleaned(t *testing.T) {
	for i, tc := range []struct {
		name     string
		manifest bool // an upload's manifest is stored in the root the copies are in
	}{
		{name: "no manifest in their root"},
		{name: "a manifest in their root", manifest: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			e.versioned2126(t)
			parent := fmt.Sprintf("tag-cleaned-2126-%d-%d", i, time.Now().UnixNano())
			prefix := parent + "//j"
			src := writeSourceTree(t, files2126)
			id := e.uploadedIDWith(t, src, prefix, "--force-direct-upload")
			copies, kept := e.cleanedCopies2126(t, parent, id)
			if tc.manifest {
				e.putObject(t, parent+"/j/uploads/"+id+"/"+manifest.ManifestFileName, "cargoship-test 2126")
			}
			copyTagged := func(want bool, run string) {
				t.Helper()
				for _, k := range copies {
					_, tagged := e.tags(t, k)[lifecycle.ChunkTagKey]
					assert.Equal(t, want, tagged, "%s: %s", run, k)
				}
				for _, k := range kept {
					assert.NotContains(t, e.tags(t, k), lifecycle.ChunkTagKey, "%s: %s is left untagged", run, k)
				}
			}
			report := func(out string) map[string]any {
				t.Helper()
				var r map[string]any // the report, which the run's error follows
				require.NoError(t, json.NewDecoder(strings.NewReader(out)).Decode(&r), out)
				named, _ := r["kept_cleaned_copies"].([]any)
				want := []any{kept[0]}
				if tc.manifest {
					want = []any{copies[0], copies[1], kept[0]}
				}
				assert.ElementsMatch(t, want, named, "the copies no flag tags are named kept: %s", out)
				return r
			}

			out, err := e.tagExisting(t, prefix, "--json")
			if tc.manifest {
				require.NoError(t, err, "no flag would tag them:\n%s", out)
			} else {
				require.Error(t, err, out)
				assert.Equal(t, ExitError, ExitCode(err), "%v", err)
			}
			r := report(out)
			for rel := range files2126 {
				assert.Equal(t, lifecycle.ChunkTagValue, e.tags(t, prefix+"/uploads/"+id+"/files/"+rel)[lifecycle.ChunkTagKey],
					"%s is tagged", rel)
			}
			copyTagged(false, "no flag")
			keptObjects, _ := r["kept_objects"].([]any)
			var keptKeys []any
			for _, o := range keptObjects {
				k, _ := o.(map[string]any)
				keptKeys = append(keptKeys, k["key"])
				assert.Contains(t, k["reason"], "which holds no manifest", "%v", k)
				assert.Equal(t, true, k["allow_outside_tags"], "%v", k)
			}
			if tc.manifest {
				assert.Empty(t, keptKeys, "the copies are in kept_cleaned_copies: %s", out)
			} else {
				assert.ElementsMatch(t, []any{copies[0], copies[1]}, keptKeys, "the copies are kept: %s", out)
			}
			// #2147 review, L2: the fields of v0.51.1 count what they
			// counted then, the files; the copies are counted apart.
			assert.Equal(t, float64(3), r["objects"], "objects counts the files: %s", out)
			assert.Equal(t, float64(3), r["tagged"], "and tagged: %s", out)
			assert.Equal(t, float64(0), r["cleaned_copies_tagged"], "no copy is tagged: %s", out)

			out, err = e.tagExisting(t, prefix, "--json", "--allow-outside-objects")
			if tc.manifest {
				require.NoError(t, err, out)
				report(out)
				copyTagged(false, "the flag")
				return
			}
			require.NoError(t, err, out)
			r = report(out)
			copyTagged(true, "the flag")
			assert.Equal(t, float64(2), r["cleaned_copies"], "--json counts the copies tagged: %s", out)
			assert.Equal(t, float64(2), r["cleaned_copies_tagged"], "the copies tagged are counted apart: %s", out)
			assert.ElementsMatch(t, []any{copies[0], copies[1]}, r["outside_objects"], "and named: %s", out)
			assert.Equal(t, float64(3), r["already_tagged"], "the files were tagged before: %s", out)
		})
	}
}

// TestDelete_KeepsTheEntryOpenOnTheCopyItKeeps pins #2126 against what a
// delete records in the budget store (#2131). A resume books the copies it
// keeps under the prefix cleaned (#2125), and a delete counted only the
// files the manifest records there (cleanedFilesOf). So a delete that kept
// the nested copy, which is still stored and billed, found nothing of the
// upload left, and closed its entry whole, which errs low. It counts the
// copies it looks for with those files, so the entry stays open on that
// one. #2163: and on gone.txt, which is neither a file the manifest records
// nor a copy of one, as the rule of a resume's sweep counts it
// (manifest.CleanedLeftoverOf): a resume may keep and book such an object.
// Here none ran, and nothing booked it, so the close records the deletion
// short by its size, deleted being what is open less what is left
// (AccrualEntry.deletedOf), and a reconcile books the rest once it is gone,
// which errs high (#2163 review, N2). #2782 review, round 3: the record
// counts that root whole, and delete names what it leaves there as Not
// deleted. Round 5, 2: gone.txt alone. The nested copy it keeps is named
// once, where it says it keeps it, and was listed again as Not deleted,
// with another reason, and counted there twice.
func TestDelete_KeepsTheEntryOpenOnTheCopyItKeeps(t *testing.T) {
	e := newUploadEmulator(t)
	e.versioned2126(t)
	deletionStore(t)
	parent := fmt.Sprintf("delete-accrual-2126-%d", time.Now().UnixNano())
	prefix := parent + "//j"
	src := writeSourceTree(t, files2126)
	id := e.uploadedIDWith(t, src, prefix, "--force-direct-upload", "--project", "p")
	require.Len(t, openEntriesOf(t, id), 1)
	_, kept := e.cleanedCopies2126(t, parent, id)

	out, err := runOut(t, NewDeleteCmd(), "s3://"+e.bucket+"/"+prefix+"/uploads/"+id, "--region", testRegion, "--yes")
	require.NoError(t, err, out)
	t.Log(out)
	require.True(t, e.stored2126(t, kept[0]), "the nested copy is kept")
	require.True(t, e.stored2126(t, kept[1]), "and gone.txt")
	entries := accrualEntryOf(t, id)
	require.Len(t, entries, 1)
	require.Len(t, entries[0].Closes, 1, "%+v", entries[0].Closes)
	c := entries[0].Closes[0]
	assert.False(t, c.Whole, "the copy it keeps is still stored")
	assert.Equal(t, []int64{int64(len(files2126["wp/uploads/2024/c.txt"]) + len("cargoship-test 2126 gone\n")), 2},
		[]int64{c.RemainingBytes, c.RemainingObjects}, "what is left is the nested copy, and gone.txt (#2163)")
	assert.Contains(t, out, fmt.Sprintf("Not deleted:      1 object(s) under s3://%s/%s/j/uploads/%s/", e.bucket, parent, id),
		"delete names what the entry stays open on that it says nothing else of")
	assert.Contains(t, out, "     - s3://"+e.bucket+"/"+kept[1]+"\n", "delete names gone.txt")
	assert.Equal(t, 2, strings.Count(out, "     - s3://"+e.bucket+"/"+kept[0]+"\n"),
		"the nested copy is named once in each summary, the one before the prompt and the one after, as Kept")
	assert.Contains(t, out, "Kept:             1 copy of the files there, each in an upload root below this upload's")
	assert.Len(t, openEntriesOf(t, id), 1, "and accrues")
}

// listings2126 counts the LISTs the commands make through listingProxy2126.
type listings2126 struct {
	mu   sync.Mutex
	full map[string]int // by prefix, each LIST that asks for more than one key
}

// take returns how many LISTs of prefix that ask for more than one key were
// made since the last take of it.
func (l *listings2126) take(prefix string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	n := l.full[prefix]
	delete(l.full, prefix)
	return n
}

// listingProxy2126 points the commands (useEndpoint) at a proxy in front of
// the emulator that counts each ListObjectsV2 by its prefix and refuses, with
// 403 AccessDenied, each of a prefix that starts with deny, as S3 refuses a
// role whose s3:ListBucket has an s3:prefix condition on the prefix as typed
// a listing under the prefix cleaned. An empty deny refuses none.
func listingProxy2126(t *testing.T, deny string) *listings2126 {
	t.Helper()
	target, err := url.Parse(substrateURL)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(target)
	l := &listings2126{full: map[string]int{}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if q := r.URL.Query(); r.Method == http.MethodGet && q.Get("list-type") == "2" {
			p := q.Get("prefix")
			if deny != "" && strings.HasPrefix(p, deny) {
				w.Header().Set("Content-Type", "application/xml")
				w.WriteHeader(http.StatusForbidden)
				_, _ = fmt.Fprint(w, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>AccessDenied</Code><Message>Access Denied</Message></Error>`)
				return
			}
			if q.Get("max-keys") != "1" {
				l.mu.Lock()
				l.full[p]++
				l.mu.Unlock()
			}
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	useEndpoint(t, srv.URL)
	return l
}

// TestDelete_LeavesTheCopiesInARootS3DeniesListing pins #2147 review M1 and
// L1 for `cargoship delete`. A role whose s3:ListBucket has an s3:prefix
// condition on x//j is denied a listing of x/j/uploads/<id>/files/, where
// the copies are. The delete goes on: it deletes the upload, leaves the
// copies, and says so. The budget store's record didn't list that root for
// the copies it left, found nothing of the upload left, and closed its entry
// whole while they stay stored and billed, which errs low. The record now
// lists it, and leaves the upload out when S3 denies that too, saying the
// budget store doesn't record the deletion, as #2131 does for a root it
// can't list. Without the copies left out of what is deleted, the delete
// failed, listing their root, and deleted nothing.
func TestDelete_LeavesTheCopiesInARootS3DeniesListing(t *testing.T) {
	e := newUploadEmulator(t)
	e.versioned2126(t)
	deletionStore(t)
	parent := fmt.Sprintf("delete-denied-2126-%d", time.Now().UnixNano())
	prefix := parent + "//j"
	src := writeSourceTree(t, files2126)
	id := e.uploadedIDWith(t, src, prefix, "--force-direct-upload", "--project", "p")
	require.Len(t, openEntriesOf(t, id), 1)
	copies, kept := e.cleanedCopies2126(t, parent, id)
	listingProxy2126(t, parent+"/j/")

	out, err := runOut(t, NewDeleteCmd(), "s3://"+e.bucket+"/"+prefix+"/uploads/"+id, "--region", testRegion, "--yes")
	require.NoError(t, err, out)
	t.Log(out)
	for rel := range files2126 {
		assert.False(t, e.stored2126(t, prefix+"/uploads/"+id+"/files/"+rel), "%s is deleted", rel)
	}
	for _, k := range append(copies, kept...) {
		assert.True(t, e.stored2126(t, k), "%s is left", k)
	}
	assert.Contains(t, out, "S3 denied listing s3://"+e.bucket+"/"+parent+"/j/uploads/"+id+"/files/", "the delete says it left them")
	assert.Contains(t, out, fmt.Sprintf("The budget store doesn't record this deletion of upload %q", id),
		"and that the budget store doesn't record it")
	entries := accrualEntryOf(t, id)
	require.Len(t, entries, 1)
	assert.Empty(t, entries[0].Closes, "the copies are stored: the entry isn't closed")
	assert.Len(t, openEntriesOf(t, id), 1, "and accrues")
	e.deniedCopiesSaid2126(t, out, parent, id, "delete", copies, kept)
}

// deniedCopiesSaid2126 pins #2147 review R1 on out, a delete's or prune's
// (what) under --yes or --force that S3 denied listing upload id's files/
// root under parent/j. Once the deletion removes the manifest, nothing names
// the copies it left there, and `budget reconcile --apply`, which the
// warnings sent the operator to, closed the entry as gone while they stayed
// stored and billed. So the warning names each copy it would have deleted,
// says nothing names them then, and says what to do first, and how to
// remove them by hand after, and nothing sends the operator to reconcile
// before they are. It names none it would keep (unnamed): a nested one, or,
// for prune, the copy of a file a kept version reads. #2136: a reconcile
// keeps the entry open while their upload's root there holds objects, or S3
// denies listing it, and the warning says so.
func (e *uploadEmulator) deniedCopiesSaid2126(t *testing.T, out, parent, id, what string, named, unnamed []string) {
	t.Helper()
	for _, k := range named {
		assert.Contains(t, out, "     - s3://"+e.bucket+"/"+k+"\n", "the warning names %s", k)
	}
	for _, k := range unnamed {
		assert.NotContains(t, out, "s3://"+e.bucket+"/"+k, "and not %s, which the %s keeps", k, what)
	}
	assert.Contains(t, out, "nothing names them", "it says they are orphaned then")
	assert.Contains(t, out, "answer no, allow s3:ListBucket on that prefix, and run the "+what+" again", "what to do first")
	assert.Contains(t, out, "aws s3 ls s3://"+e.bucket+"/"+parent+"/j/uploads/"+id+"/", "and how to check their root after")
	assert.Contains(t, out, "aws s3api delete-object --bucket "+e.bucket+" --key", "and remove them")
	assert.NotContains(t, out, "reconcile --apply` finds it gone", "reconcile closes the entry while they stay billed")
	assert.Contains(t, out, "`cargoship budget reconcile --apply` keeps "+map[string]string{"delete": "this upload's",
		"prune": "the pruned versions'"}[what]+" budget entries open while s3://"+e.bucket+"/"+parent+"/j/uploads/"+id+
		"/ holds objects, or S3 denies listing it\n",
		"a reconcile holds the entries until they are removed (#2136)")
	assert.NotContains(t, out, "while they stay billed", "and doesn't close them while they are stored")
}

// TestPrune_LeavesTheCopiesInARootS3DeniesListing is the delete pin's for
// dataset prune: pruning v1 deletes its a.txt, leaves the copies in the root
// S3 denies listing, says so, and leaves v1 out of the budget store's record.
func TestPrune_LeavesTheCopiesInARootS3DeniesListing(t *testing.T) {
	e := newUploadEmulator(t)
	e.versioned2126(t)
	deletionStore(t)
	ctx := context.Background()
	parent := fmt.Sprintf("prune-denied-2126-%d", time.Now().UnixNano())
	prefix := parent + "//j"
	src := writeSourceTree(t, files2126)
	v1 := e.uploadedIDWith(t, src, prefix, "--force-direct-upload", "--project", "p")
	copies, kept := e.cleanedCopies2126(t, parent, v1)
	touchFile(t, src, "a.txt", "cargoship-test 2126 a, v2\n", time.Now().Add(time.Minute))
	out, err := e.upload(t, src, prefix, "--force-direct-upload", "--project", "p", "--incremental", "--prev-manifest",
		e.prevManifestFile(t, prefix, v1))
	require.NoError(t, err, out)
	m1, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, v1)
	require.NoError(t, err)
	ds, err := manifest.DatasetIDOf(ctx, m1, nil)
	require.NoError(t, err)
	require.Len(t, openEntriesOf(t, v1), 1)
	listingProxy2126(t, parent+"/j/")

	out, err = runOut(t, NewDatasetCmd(), "prune", "s3://"+e.bucket+"/"+prefix, "--dataset-id", ds, "--keep-last", "1",
		"--region", testRegion, "--force")
	require.NoError(t, err, out)
	t.Log(out)
	assert.False(t, e.stored2126(t, prefix+"/uploads/"+v1+"/files/a.txt"), "v1's a.txt is pruned")
	for _, k := range append(copies, kept...) {
		assert.True(t, e.stored2126(t, k), "%s is left", k)
	}
	assert.Contains(t, out, "S3 denied listing s3://"+e.bucket+"/"+parent+"/j/uploads/"+v1+"/files/", "the prune says it left them")
	assert.Contains(t, out, fmt.Sprintf("The budget store doesn't record this deletion of upload %q", v1),
		"and that the budget store doesn't record it")
	entries := accrualEntryOf(t, v1)
	require.Len(t, entries, 1)
	assert.Empty(t, entries[0].Closes, "the copies are stored: the entry isn't closed")
	// The copy of b.txt, which v2 reads, it would keep.
	e.deniedCopiesSaid2126(t, out, parent, v1, "prune", copies[:1], []string{copies[1], kept[0], kept[1]})
}

// TestPrune_ListsTheCopiesRootOnceBeforeThePrompt pins #2147 review's first
// nit: a prune listed the root of the pruned versions' copies under the
// prefix cleaned twice before its prompt, once to say which it deletes and
// once with the rest of what it deletes. It lists it once; the one-key LIST
// that asks whether the root holds anything isn't counted.
func TestPrune_ListsTheCopiesRootOnceBeforeThePrompt(t *testing.T) {
	e := newUploadEmulator(t)
	e.versioned2126(t)
	ctx := context.Background()
	parent := fmt.Sprintf("prune-listing-2126-%d", time.Now().UnixNano())
	prefix := parent + "//j"
	src := writeSourceTree(t, files2126)
	v1 := e.uploadedIDWith(t, src, prefix, "--force-direct-upload")
	copies, _ := e.cleanedCopies2126(t, parent, v1)
	touchFile(t, src, "a.txt", "cargoship-test 2126 a, v2\n", time.Now().Add(time.Minute))
	out, err := e.upload(t, src, prefix, "--force-direct-upload", "--incremental", "--prev-manifest",
		e.prevManifestFile(t, prefix, v1))
	require.NoError(t, err, out)
	m1, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, v1)
	require.NoError(t, err)
	ds, err := manifest.DatasetIDOf(ctx, m1, nil)
	require.NoError(t, err)
	l := listingProxy2126(t, "")
	root := parent + "/j/uploads/" + v1 + "/files/"

	out, err = runOut(t, NewDatasetCmd(), "prune", "s3://"+e.bucket+"/"+prefix, "--dataset-id", ds, "--keep-last", "1",
		"--region", testRegion, "--force")
	require.NoError(t, err, out)
	t.Log(out)
	assert.False(t, e.stored2126(t, copies[0]), "the copy of a.txt is pruned")
	assert.Equal(t, 1, l.take(root), "%s is listed once", root)
}
