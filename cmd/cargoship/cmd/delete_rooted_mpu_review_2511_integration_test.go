//go:build integration

package cmd

import (
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// copyID2514 is the upload ID a copy of another upload is stored as.
const copyID2514 = "20261216-2514000000c0ffee"

// interruptedRootedCopy2514 stores upload a under x as an interrupted upload
// whose partial manifest records the prefix "/x": with held, its data held
// rooted under /x/uploads/<a>/; without, at x/uploads/<a>/, with the
// multipart upload of a chunk left open under /x/uploads/<a>/. Then it
// copies everything under x/uploads/<a>/ to x/uploads/<copyID2514>/, as `aws
// s3 cp --recursive` copies it: the copy's partial manifest records upload
// ID a.
func (e *uploadEmulator) interruptedRootedCopy2514(t *testing.T, held bool) (a string) {
	t.Helper()
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 2514 a\n"})
	_, err := e.upload(t, src, "x", "--direct-upload=false")
	require.NoError(t, err)
	a = e.newUploadID(t, "x")
	if held {
		e.rootUpload(t, "x", a)
	} else {
		e.unrootUpload(t, "x", a)
		e.openRootedMPU2484(t, a)
	}
	final := "x/uploads/" + a + "/" + manifest.ManifestFileNameGZ
	e.put2141(t, "x/uploads/"+a+"/"+manifest.PartialManifestFileNameGZ, e.objectBody(t, final))
	e.deleteKeys(t, final)
	for _, k := range e.keys(t, "x/uploads/"+a) {
		e.put2141(t, "x/uploads/"+copyID2514+"/"+strings.TrimPrefix(k, "x/uploads/"+a+"/"), e.objectBody(t, k))
	}
	return a
}

// TestDelete_ACopyOfAnInterruptedRootedUploadIsRefused pins #2514 and I1 of
// the #2511 review. --allow-relocated re-keys a final manifest to the upload
// it is read as, not a partial one, which keeps the ID of the run that wrote
// it. So the delete of a copy of an interrupted upload whose partial
// manifest records "/x" built its rooted roots from the original's ID: its
// dry run listed the original's data held rooted under /x/uploads/<a>/ for
// deletion, which --allow-dependents deleted, and it aborted the multipart
// upload the original's run left open there. Such a copy is refused, and
// nothing of the original is touched.
func TestDelete_ACopyOfAnInterruptedRootedUploadIsRefused(t *testing.T) {
	for _, tc := range []struct {
		name string
		held bool
	}{
		{name: "the original's data held rooted (#2514)", held: true},
		{name: "a multipart upload of the original open under its rooted root (I1)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newVersionedUploadEmulator(t)
			a := e.interruptedRootedCopy2514(t, tc.held)
			rootedMPUEndpoint2484(t, false, false)
			before := e.bucketState(t, "x")
			mpus := e.openMultipartKeys(t, "/x/uploads/"+a)
			original := append(e.keys(t, "/x/uploads/"+a), mpus...)
			require.NotEmpty(t, original)
			url := "s3://" + e.bucket + "/x/uploads/" + copyID2514

			for _, args := range [][]string{{"--dry-run"}, {"--allow-dependents", "--yes"}, {"--yes"}} {
				out, err := runOut(t, NewDeleteCmd(), append([]string{url, "--region", testRegion, "--allow-relocated"},
					args...)...)
				t.Log(out)
				require.Error(t, err, "%v: the delete of the copy went on:\n%s", args, out)
				t.Log(err)
				assert.Contains(t, err.Error(), "refusing to delete upload "+copyID2514+": its partial manifest records "+
					"upload ID \""+a+"\" and the prefix \"/x\", so it is a copy of upload "+a)
				assert.Contains(t, err.Error(), "Nothing was deleted")
				for _, k := range original {
					assert.NotContains(t, out, k, "%v: it lists the original's", args)
				}
				assert.Equal(t, before, e.bucketState(t, "x"), "%v: nothing was deleted", args)
				assert.Equal(t, mpus, e.openMultipartKeys(t, "/x/uploads/"+a), "%v: nothing was aborted", args)
			}
		})
	}
}

// TestDelete_LeavesOpenTheMultipartUploadsOfOtherUploads pins I4 and N3 of
// the #2511 review: the multipart uploads delete aborts under an upload's
// roots are only those under them. The emulator ignores the Prefix of
// ListMultipartUploads (#1715), so the root's trailing slash in delete's
// filter is the only guard against a sibling ID; a copy under another
// prefix has no rooted root; and an upload with no manifest has its
// multipart uploads aborted under /p/uploads/<id>/ only, not under the root
// path.Join cleaned its prefix to, /x/y/uploads/<id>/ for x//y, which is in
// another dataset's uploads/ tree.
func TestDelete_LeavesOpenTheMultipartUploadsOfOtherUploads(t *testing.T) {
	sibling := func(prefix, id string) string { return prefix + "/uploads/" + id + "X/shard-0/sibling.tar.zst" }
	for _, tc := range []struct {
		name   string
		prefix string
		// shape stores what is deleted, the URL of which it returns, and
		// the multipart uploads it must abort and those it must leave open.
		shape func(e *uploadEmulator, t *testing.T, id string) (url string, aborted, kept []string)
	}{
		{name: "siblings of an upload with no manifest", prefix: "x",
			shape: func(e *uploadEmulator, t *testing.T, id string) (string, []string, []string) {
				url := e.orphanUpload(t, "x", id)
				e.openRootedMPU2484(t, id)
				return url, []string{rootedMPU2484(id)}, e.openSiblings2511(t, sibling("/x", id), sibling("x", id))
			}},
		{name: "siblings of a moved upload whose manifest records /x", prefix: "x",
			shape: func(e *uploadEmulator, t *testing.T, id string) (string, []string, []string) {
				e.unrootUpload(t, "x", id)
				e.openRootedMPU2484(t, id)
				return "s3://" + e.bucket + "/x/uploads/" + id, []string{rootedMPU2484(id)},
					e.openSiblings2511(t, sibling("/x", id), sibling("x", id))
			}},
		{name: "a copy under another prefix of a moved upload whose manifest records /x", prefix: "x",
			shape: func(e *uploadEmulator, t *testing.T, id string) (string, []string, []string) {
				e.unrootUpload(t, "x", id)
				e.openRootedMPU2484(t, id)
				for _, k := range e.keys(t, "x/uploads/"+id) {
					e.put2141(t, "y/"+strings.TrimPrefix(k, "x/"), e.objectBody(t, k))
				}
				return "s3://" + e.bucket + "/y/uploads/" + id, nil, []string{rootedMPU2484(id)}
			}},
		{name: "the cleaned root of an upload with no manifest", prefix: "x//y",
			shape: func(e *uploadEmulator, t *testing.T, id string) (string, []string, []string) {
				url := e.orphanUpload(t, "x//y", id)
				own, cleaned := "/x//y/uploads/"+id+"/shard-3/c.tar.zst", "/x/y/uploads/"+id+"/shard-3/c.tar.zst"
				e.openMultipart(t, own)
				e.openMultipart(t, cleaned)
				return url, []string{own}, []string{cleaned}
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newVersionedUploadEmulator(t)
			src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 2511 a\n"})
			_, err := e.upload(t, src, tc.prefix, "--direct-upload=false")
			require.NoError(t, err)
			id := e.newUploadID(t, tc.prefix)
			url, aborted, kept := tc.shape(e, t, id)
			rootedMPUEndpoint2484(t, false, false)
			open := func() map[string]bool {
				keys := map[string]bool{}
				for _, k := range append(e.openMultipartKeys(t, "x"), e.openMultipartKeys(t, "/x")...) {
					keys[k] = true
				}
				return keys
			}
			require.Subset(t, slices.Collect(maps.Keys(open())), append(append([]string(nil), aborted...), kept...))

			args := []string{url, "--region", testRegion, "--yes"}
			if strings.HasPrefix(url, "s3://"+e.bucket+"/y/") {
				args = append(args, "--allow-relocated")
			}
			out, err := runOut(t, NewDeleteCmd(), args...)
			t.Log(out)
			require.NoError(t, err, out)
			assert.Contains(t, out, "Deletion complete!")
			now := open()
			for _, k := range aborted {
				assert.False(t, now[k], "%s, the upload's, is left open", k)
			}
			for _, k := range kept {
				assert.True(t, now[k], "%s, which isn't the upload's, was aborted", k)
			}
		})
	}
}

// openSiblings2511 opens a multipart upload at each of keys, the keys of an
// upload whose ID has the deleted one's as a prefix, and returns them.
func (e *uploadEmulator) openSiblings2511(t *testing.T, keys ...string) []string {
	t.Helper()
	for _, k := range keys {
		e.openMultipart(t, k)
	}
	return keys
}

// TestDelete_ARefusedListPartsUnderTheRootedRootRefuses pins I2 of the #2511
// review. On AWS, s3:ListBucketMultipartUploads takes no prefix condition,
// so a role whose object actions are granted on b/x/* lists the multipart
// uploads under /x/uploads/<id>/, and is refused the listing of their parts
// (s3:ListMultipartUploadParts, granted per object key). delete took that for
// a refused listing: it said none of the upload was likely open there,
// named s3:ListBucketMultipartUploads, which the role has, and said
// "Deletion complete!" with the multipart upload it had listed left open;
// under a version before format 2.3 it refused with that same remedy. The
// upload is known to be open, so the delete is refused, naming its key and
// the object-level grants.
func TestDelete_ARefusedListPartsUnderTheRootedRootRefuses(t *testing.T) {
	for _, tc := range []struct {
		name string
		old  bool // a version of the dataset is format 2.2
	}{
		{name: "a dataset this build wrote"},
		{name: "a version before format 2.3", old: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newVersionedUploadEmulator(t)
			src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 2511 a\n"})
			_, err := e.upload(t, src, "x", "--direct-upload=false")
			require.NoError(t, err)
			v1 := e.newUploadID(t, "x")
			if tc.old {
				e.formatBefore2141(t, "x", v1)
			}
			touchFile(t, src, "b.txt", "cargoship-test 2511 b\n", time.Now().Add(-time.Hour))
			_, err = e.upload(t, src, "x", "--direct-upload=false")
			require.NoError(t, err)
			id := e.newUploadID(t, "x", v1)
			url := e.orphanUpload(t, "x", id)
			e.openRootedMPU2484(t, id)
			rootedMPUEndpoint2511(t, deny2511{parts: true})
			before := e.bucketState(t, "x")

			out, err := runOut(t, NewDeleteCmd(), url, "--region", testRegion, "--yes")
			t.Log(out)
			require.Error(t, err, "the delete went on past a multipart upload it listed:\n%s", out)
			t.Log(err)
			assert.Contains(t, err.Error(), "refusing to delete upload "+id+": it has no manifest, and a multipart upload "+
				"is open at s3://"+e.bucket+"/"+rootedMPU2484(id))
			assert.Contains(t, err.Error(), "allow s3:ListMultipartUploadParts and s3:AbortMultipartUpload on "+
				"arn:aws:s3:::"+e.bucket+"//x/uploads/"+id+"/*")
			assert.Contains(t, err.Error(), "which a grant on arn:aws:s3:::"+e.bucket+"/x/* doesn't cover")
			assert.Contains(t, err.Error(), "Nothing was deleted")
			assert.NotContains(t, err.Error()+out, "ListBucketMultipartUploads", "the role has that")
			assert.NotContains(t, out, "likely open")
			assert.NotContains(t, out, "Deletion complete!")
			assert.Equal(t, before, e.bucketState(t, "x"))
			assert.Equal(t, []string{rootedMPU2484(id)}, e.openMultipartKeys(t, "/x/uploads/"+id))
		})
	}
}

// TestDelete_ARefusedAbortUnderTheRootedRootNamesIt pins I3 of the #2511
// review: an abort S3 refuses under /x/uploads/<id>/ stops the delete, as
// one under x/uploads/<id>/ does (#1616), but the error named "uploads/<id>/",
// and the remedy s3:AbortMultipartUpload "under uploads/<id>/", which a role
// whose object actions are granted on b/x/* has. They name the rooted root,
// and its object-level grant.
func TestDelete_ARefusedAbortUnderTheRootedRootNamesIt(t *testing.T) {
	e := newVersionedUploadEmulator(t)
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 2511 a\n"})
	_, err := e.upload(t, src, "x", "--direct-upload=false")
	require.NoError(t, err)
	id := e.newUploadID(t, "x")
	url := e.orphanUpload(t, "x", id)
	e.openRootedMPU2484(t, id)
	rootedMPUEndpoint2511(t, deny2511{abort: true})
	before := e.bucketState(t, "x")

	out, err := runOut(t, NewDeleteCmd(), url, "--region", testRegion, "--yes")
	t.Log(out)
	require.Error(t, err, out)
	t.Log(err)
	assert.Contains(t, err.Error(), "deletion stopped, nothing was deleted: 1 multipart upload(s) under s3://"+e.bucket+
		"//x/uploads/"+id+"/ could not be aborted")
	assert.Contains(t, out, "Make sure this role may s3:AbortMultipartUpload on arn:aws:s3:::"+e.bucket+"//x/uploads/"+
		id+"/* (a grant on arn:aws:s3:::"+e.bucket+"/x/* doesn't cover a key under s3://"+e.bucket+"//x/)")
	assert.Equal(t, before, e.bucketState(t, "x"))
	assert.Len(t, e.openMultipartKeys(t, "/x/uploads/"+id), 1)
}

// TestDelete_ARecheckThatDisagreesWithTheFirstLookRefuses pins N2 of the
// #2511 review. The re-check just before the delete refused only a listing
// of the multipart uploads under /x/uploads/<id>/ that failed where the
// first look had listed them. One the first look found refused, whose
// warning said one open there isn't aborted, that lists at the re-check
// aborted what neither the summary nor the prompt showed; one that failed
// otherwise at the re-check went on unjudged. Either is refused.
func TestDelete_ARecheckThatDisagreesWithTheFirstLookRefuses(t *testing.T) {
	for _, tc := range []struct {
		name, then string
		want       string
	}{
		{name: "refused, then listed", want: "which failed before the prompt"},
		{name: "refused, then failed otherwise", then: "InvalidRequest", want: "failed otherwise than before the prompt"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newVersionedUploadEmulator(t)
			src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 2511 a\n"})
			_, err := e.upload(t, src, "x", "--direct-upload=false")
			require.NoError(t, err)
			id := e.newUploadID(t, "x")
			url := e.orphanUpload(t, "x", id)
			e.openRootedMPU2484(t, id)
			rootedMPUEndpoint2511(t, deny2511{uploads: true, first: true, then: tc.then})
			before := e.bucketState(t, "x")

			out, err := runOut(t, NewDeleteCmd(), url, "--region", testRegion, "--yes")
			t.Log(out)
			require.Error(t, err, "the delete went on past a re-check that disagreed with the summary:\n%s", out)
			t.Log(err)
			assert.Contains(t, err.Error(), "unable to re-check upload "+id+" just before the delete, so nothing was "+
				"deleted: the listing of the multipart uploads under s3://"+e.bucket+"//x/uploads/"+id+"/")
			assert.Contains(t, err.Error(), tc.want)
			assert.Equal(t, before, e.bucketState(t, "x"))
			assert.Len(t, e.openMultipartKeys(t, "/x/uploads/"+id), 1, "nothing was aborted")
		})
	}
}

// TestDelete_SaysBesideTheResultWhatItCouldntLookAt pins N5 of the #2511
// review: the warning that S3 refused the listing under /x/uploads/<id>/ of
// an upload with no manifest went to stderr before the summary, and nothing
// beside "Deletion complete!" said a multipart upload may be left open, or
// objects left, there.
func TestDelete_SaysBesideTheResultWhatItCouldntLookAt(t *testing.T) {
	for _, tc := range []struct {
		name string
		deny deny2511
		want string
	}{
		{"the objects' listing refused", deny2511{objects: true}, "S3 refused the listing of the objects there"},
		{"the multipart uploads' listing refused", deny2511{uploads: true},
			"S3 refused the listing of the multipart uploads there, so one open there isn't aborted"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newVersionedUploadEmulator(t)
			src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 2511 a\n"})
			_, err := e.upload(t, src, "x", "--direct-upload=false")
			require.NoError(t, err)
			id := e.newUploadID(t, "x")
			url := e.orphanUpload(t, "x", id)
			rootedMPUEndpoint2511(t, tc.deny)

			out, err := runOut(t, NewDeleteCmd(), url, "--region", testRegion, "--yes")
			t.Log(out)
			require.NoError(t, err, out)
			result := out[strings.Index(out, "Deletion complete!"):]
			assert.Contains(t, result, "Not looked at:    s3://"+e.bucket+"//x/uploads/"+id+"/: "+tc.want)
		})
	}
}

// TestDelete_AnUnreadablePartialSaysTheRootedRootIsntLookedAt pins N4 of the
// #2511 review: a delete with --allow-unreadable of an interrupted upload
// whose partial manifest can't be read doesn't know whether it records
// "/x", so it lists nothing under /x/uploads/<id>/, and said nothing of it.
func TestDelete_AnUnreadablePartialSaysTheRootedRootIsntLookedAt(t *testing.T) {
	e := newVersionedUploadEmulator(t)
	src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 2511 a\n"})
	_, err := e.upload(t, src, "x", "--direct-upload=false")
	require.NoError(t, err)
	id := e.newUploadID(t, "x")
	e.deleteKeys(t, "x/uploads/"+id+"/"+manifest.ManifestFileNameGZ)
	e.put2141(t, "x/uploads/"+id+"/"+manifest.PartialManifestFileNameGZ, []byte("cargoship-test 2511: not gzip"))
	rootedMPUEndpoint2484(t, false, false)

	out, err := runOut(t, NewDeleteCmd(), "s3://"+e.bucket+"/x/uploads/"+id, "--region", testRegion, "--yes",
		"--allow-unreadable")
	t.Log(out)
	require.NoError(t, err, out)
	assert.Contains(t, out, "Not looked at:    s3://"+e.bucket+"//x/uploads/"+id+"/, where a release before v0.44.0 "+
		"stored an upload to s3://"+e.bucket+"//x: the partial manifest that would say whether this upload was one "+
		"can't be read")
}
