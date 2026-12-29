//go:build integration

package cmd

import (
	"context"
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
// nothing of the original is touched. #2511 review 2: without
// --allow-relocated too, whose refusal named that flag as the way. #2511
// review 3, T1: read under a spelling of the prefix NormalizePrefix folds,
// x/, as HeldRootedAt folds it, or the delete of the copy deletes the
// original's data held rooted.
func TestDelete_ACopyOfAnInterruptedRootedUploadIsRefused(t *testing.T) {
	for _, tc := range []struct {
		name   string
		held   bool
		prefix string // the --prefix the copy is deleted under, for its URL's x
	}{
		{name: "the original's data held rooted (#2514)", held: true},
		{name: "a multipart upload of the original open under its rooted root (I1)"},
		{name: "held rooted, the copy read under x with a trailing slash (T1)", held: true, prefix: "x/"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newVersionedUploadEmulator(t)
			a := e.interruptedRootedCopy2514(t, tc.held)
			rootedMPUEndpoint2484(t, false, false)
			before := e.bucketState(t, "x")
			mpus := e.openMultipartKeys(t, "/x/uploads/"+a)
			original := append(e.keys(t, "/x/uploads/"+a), mpus...)
			require.NotEmpty(t, original)
			target := []string{"s3://" + e.bucket + "/x/uploads/" + copyID2514}
			if tc.prefix != "" {
				target = []string{"--bucket", e.bucket, "--prefix", tc.prefix, "--upload-id", copyID2514}
			}

			for _, args := range [][]string{{"--allow-relocated", "--dry-run"},
				{"--allow-relocated", "--allow-dependents", "--yes"}, {"--allow-relocated", "--yes"}, {"--yes"}} {
				out, err := runOut(t, NewDeleteCmd(), append(append([]string{"--region", testRegion}, target...), args...)...)
				t.Log(out)
				require.Error(t, err, "%v: the delete of the copy went on:\n%s", args, out)
				t.Log(err)
				assert.Contains(t, err.Error(), "refusing to delete upload "+copyID2514+": its partial manifest records "+
					"upload ID \""+a+"\" and the prefix \"/x\", so it is a copy of upload "+a)
				// #2577: a release before v0.52.0, not v0.44.0. A v0.44.0-v0.44.1
				// `create upload --prefix /x` saved a partial manifest that
				// records "/x" under x/uploads/<id>/, and stored its chunks
				// under /x/uploads/<id>/, and so did a resume of one until v0.51.1.
				assert.Contains(t, err.Error(), "its keys name that upload's objects and multipart uploads, which may be "+
					"under s3://"+e.bucket+"//x/uploads/"+a+"/, where a release before v0.52.0 stored them. Nothing was deleted")
				assert.Contains(t, err.Error(), "Remove the copy first, by hand: delete the objects under s3://"+e.bucket+
					"/x/uploads/"+copyID2514+"/. Until they are gone, prune under this prefix is refused, and so is the "+
					"delete of upload "+a+" there")
				assert.NotContains(t, err.Error(), "re-run with --allow-relocated", "%v: that is refused", args)
				for _, k := range original {
					assert.NotContains(t, out, k, "%v: it lists the original's", args)
				}
				assert.Equal(t, before, e.bucketState(t, "x"), "%v: nothing was deleted", args)
				assert.Equal(t, mpus, e.openMultipartKeys(t, "/x/uploads/"+a), "%v: nothing was aborted", args)
			}
		})
	}
}

// TestDelete_ACopyUnderAnotherPrefixOfAnInterruptedRootedUploadIsDeleted
// pins N-a of the #2511 review, round 2. A copy of an interrupted upload whose
// partial manifest records "/x", read under y, reaches nothing of the
// original's: its rooted roots are under /x/, and delete looks only under the
// prefix read. #2514's refusal refused it too, where v0.53.0 deleted the
// copy's own objects; it deletes them again, and only them.
func TestDelete_ACopyUnderAnotherPrefixOfAnInterruptedRootedUploadIsDeleted(t *testing.T) {
	e := newVersionedUploadEmulator(t)
	a := e.interruptedRootedCopy2514(t, false)
	copied := map[string]bool{}
	for _, k := range e.keys(t, "x/uploads/"+copyID2514) {
		y := "y/" + strings.TrimPrefix(k, "x/")
		e.put2141(t, y, e.objectBody(t, k))
		copied[y] = true
	}
	require.NotEmpty(t, copied)
	rootedMPUEndpoint2484(t, false, false)
	before := e.bucketState(t, "x")
	mpus := e.openMultipartKeys(t, "/x/uploads/"+a)
	require.NotEmpty(t, mpus)

	out, err := runOut(t, NewDeleteCmd(), "s3://"+e.bucket+"/y/uploads/"+copyID2514, "--region", testRegion,
		"--allow-relocated", "--yes")
	t.Log(out)
	require.NoError(t, err, out)
	assert.Contains(t, out, "Deletion complete!")
	for _, k := range e.keys(t, "y") {
		assert.False(t, copied[k], "%s, the copy's, is left", k)
	}
	assert.Equal(t, before, e.bucketState(t, "x"), "nothing of the original's, nor of the copy under x, was deleted")
	assert.Equal(t, mpus, e.openMultipartKeys(t, "/x/uploads/"+a), "the original's multipart upload is left open")
}

// TestDelete_LeavesOpenTheMultipartUploadsOfOtherUploads pins I4 and N3 of
// the #2511 review: the multipart uploads delete aborts under an upload's
// roots are only those under them. The emulator ignores the Prefix of
// ListMultipartUploads (#1715), so the root's trailing slash in delete's
// filter is the only guard against a sibling ID; a copy under another
// prefix has no rooted root; and an upload with no manifest has its
// multipart uploads aborted under /p/uploads/<id>/ only, not under the root
// path.Join cleaned its prefix to, /x/y/uploads/<id>/ for x//y, which is in
// another dataset's uploads/ tree. #2511 review 2: nor is one whose moved
// manifest records "/x//y" (N-c), and beside the result each says it didn't
// list the multipart uploads there (N-d).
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
		{name: "the cleaned root of a moved upload whose manifest records /x//y", prefix: "x//y",
			shape: func(e *uploadEmulator, t *testing.T, id string) (string, []string, []string) {
				e.unrootUpload(t, "x//y", id)
				own, cleaned := "/x//y/uploads/"+id+"/shard-3/c.tar.zst", "/x/y/uploads/"+id+"/shard-3/c.tar.zst"
				e.openMultipart(t, own)
				e.openMultipart(t, cleaned)
				return "s3://" + e.bucket + "/x//y/uploads/" + id, []string{own}, []string{cleaned}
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
			if tc.prefix == "x//y" {
				result := out[strings.Index(out, "Deletion complete!"):]
				assert.Contains(t, result, "Not listed:       s3://"+e.bucket+"//x/y/uploads/"+id+"/, where a release "+
					"before v0.44.0 stored a direct upload's files for s3://"+e.bucket+"//x//y: it is in another "+
					"dataset's uploads/ tree, so the multipart uploads there aren't listed, and one open there isn't aborted; "+
					"S3 bills its parts until it is. To abort one, list them with `aws s3api list-multipart-uploads "+
					"--bucket "+e.bucket+" --prefix /x/y/uploads/"+id+"/`, check from its key and start time that it is "+
					"this upload's, not that dataset's, and abort it with `aws s3api abort-multipart-upload`")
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
// otherwise at the re-check went on unjudged. Either is refused, as one the
// first look listed that the re-check can't is (#2484; #2511 review 2, N-b).
func TestDelete_ARecheckThatDisagreesWithTheFirstLookRefuses(t *testing.T) {
	for _, tc := range []struct {
		name string
		deny deny2511
		want string
	}{
		{name: "refused, then listed", deny: deny2511{uploads: true, first: true},
			want: "which failed before the prompt"},
		{name: "refused, then failed otherwise", deny: deny2511{uploads: true, first: true, then: "InvalidRequest"},
			want: "failed otherwise than before the prompt"},
		{name: "listed, then refused", deny: deny2511{first: true, then: "AccessDenied"},
			want: "where it listed them before the prompt"},
		// #2545: /x//uploads/<id>/ is listed too, and its refusal at both
		// looks doesn't hide one of /x/uploads/<id>/ that listed, then failed.
		{name: "listed, then refused, past a refusal under the slash root both times",
			deny: deny2511{first: true, then: "AccessDenied", slash: true}, want: "where it listed them before the prompt"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newVersionedUploadEmulator(t)
			src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 2511 a\n"})
			_, err := e.upload(t, src, "x", "--direct-upload=false")
			require.NoError(t, err)
			id := e.newUploadID(t, "x")
			url := e.orphanUpload(t, "x", id)
			e.openRootedMPU2484(t, id)
			rootedMPUEndpoint2511(t, tc.deny)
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
// objects left, there. #2988 review, round 4: as a release since v0.51.0
// made the upload's ID, and none stores or opens anything of an upload
// there, what it says there is a note.
func TestDelete_SaysBesideTheResultWhatItCouldntLookAt(t *testing.T) {
	for _, tc := range []struct {
		name string
		deny deny2511
		want func(root string) string
	}{
		{"the objects' listing refused", deny2511{objects: true}, func(root string) string {
			return "Rooted roots:     " + root + " isn't listed, as S3 refused it; nothing of the upload is there, as " +
				"its ID has the shape each release since v0.51.0 makes, unless it was put there by hand, or the ID was given " +
				"by hand to a release before v0.51.0"
		}},
		{"the multipart uploads' listing refused", deny2511{uploads: true}, func(root string) string {
			return "Rooted roots:     the multipart uploads open under " + root + " aren't listed, as S3 refused it; " +
				"none of the upload is open there, as its ID has the shape each release since v0.51.0 makes, unless one " +
				"was opened by hand, or the ID was given by hand to a release before v0.51.0"
		}},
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
			assert.Contains(t, result, tc.want("s3://"+e.bucket+"//x/uploads/"+id+"/"))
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
	// #2545: and /x//uploads/<id>/, where a sync before v0.44.0 to s3://b//x/
	// stored one. The #2555 review, N1: "a release before v0.52.0" for both,
	// since a v0.44.0-v0.44.1 run to either stored its chunks there and its
	// partial manifest under x/uploads/<id>/, as this one is.
	note := "Not looked at:    s3://" + e.bucket + "//x/uploads/" + id + "/, where a release before v0.52.0 " +
		"stored an upload to s3://" + e.bucket + "//x, and s3://" + e.bucket + "//x//uploads/" + id + "/, where a " +
		"release before v0.52.0 stored an upload to s3://" + e.bucket + "//x/: the partial manifest that would say " +
		"whether this upload was one can't be read"
	assert.Contains(t, out, note)
	// #2511 review 2, N-d: and beside the result, as the probe's notes are.
	assert.Contains(t, out[strings.Index(out, "Deletion complete!"):], note)
}

// TestPrune_NamesARemovalThatWorksForEachPartialCopy pins S2 of the #2511
// review, round 2. A copy of an interrupted upload stops a prune of its
// prefix, and the refusal names how to remove the copy: `cargoship delete
// <copy> --allow-relocated`. Delete refuses that for a copy whose partial
// manifest records "/x" (#2514), so for that one it names the removal by hand
// that delete's refusal names; for one that records "x", the delete it names
// removes the copy. #2511 review 3, W1: the delete of the original is
// refused while the copy is there, so the removal by hand comes first, and
// each step, in that order, works.
func TestPrune_NamesARemovalThatWorksForEachPartialCopy(t *testing.T) {
	for _, tc := range []struct {
		name   string
		rooted bool // the original's partial manifest records "/x"
	}{
		{name: "a partial manifest that records /x", rooted: true},
		{name: "a partial manifest that records x"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newVersionedUploadEmulator(t)
			src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 2511 prune a\n"})
			require.NoError(t, e.sync(t, src, "x"))
			touchFile(t, src, "b.txt", "cargoship-test 2511 prune b\n", time.Now().Add(-time.Hour))
			require.NoError(t, e.sync(t, src, "x"))
			vs := deletionTestVersions(t, e, "x")
			require.Len(t, vs, 2)
			ds, err := manifest.DatasetIDOf(context.Background(), vs[0], nil)
			require.NoError(t, err)

			other := writeSourceTree(t, map[string]string{"c.txt": "cargoship-test 2511 prune c\n"})
			_, err = e.upload(t, other, "x", "--direct-upload=false")
			require.NoError(t, err)
			a := e.newUploadID(t, "x", vs[0].UploadID, vs[1].UploadID)
			if tc.rooted {
				e.unrootUpload(t, "x", a)
			}
			final := "x/uploads/" + a + "/" + manifest.ManifestFileNameGZ
			e.put2141(t, "x/uploads/"+a+"/"+manifest.PartialManifestFileNameGZ, e.objectBody(t, final))
			e.deleteKeys(t, final)
			for _, k := range e.keys(t, "x/uploads/"+a) {
				e.put2141(t, "x/uploads/"+copyID2514+"/"+strings.TrimPrefix(k, "x/uploads/"+a+"/"), e.objectBody(t, k))
			}
			base := "s3://" + e.bucket + "/x"
			url := base + "/uploads/" + copyID2514
			rootedMPUEndpoint2484(t, false, false) // the copy was written long ago

			out, err := runOut(t, NewDatasetCmd(), "prune", base, "--dataset-id", ds, "--keep-last", "1", "--dry-run",
				"--region", testRegion)
			t.Log(out)
			require.Error(t, err, out)
			t.Log(err)
			msg := err.Error()
			if !tc.rooted {
				assert.Contains(t, msg, copyID2514+": its partial manifest records upload "+a+", so it was copied or "+
					"moved here. Delete the copy: `cargoship delete "+url+" --allow-relocated` removes only the objects "+
					"under its own uploads/"+copyID2514+"/.")
				out, err := runOut(t, NewDeleteCmd(), url, "--region", testRegion, "--allow-relocated", "--yes")
				t.Log(out)
				require.NoError(t, err, "the delete prune names is refused:\n%s", out)
				assert.Empty(t, e.keys(t, "x/uploads/"+copyID2514))
				return
			}
			assert.Contains(t, msg, copyID2514+": its partial manifest records upload "+a+" and the prefix \"/x\", so it "+
				"is a copy of upload "+a+", and its keys name that upload's objects, which may be under s3://"+e.bucket+
				"//x/uploads/"+a+"/, where a release before v0.52.0 stored them: `cargoship delete` refuses it (#2514). "+
				"Remove the copy first, by hand: delete the objects under s3://"+e.bucket+"/x/uploads/"+copyID2514+
				"/. Until they are gone, prune under this prefix is refused, and so is the delete of upload "+a+" there, "+
				"as the copy's partial manifest is one neither can read. Then, to remove upload "+a+" too, delete it by "+
				"its own URL.")
			assert.NotContains(t, msg, "`cargoship delete "+url+" --allow-relocated`", "delete refuses that")

			// The remedy, step by step: the original's delete is refused
			// while the copy is there; the copy removed by hand, prune goes
			// on, and so does the original's delete.
			original := base + "/uploads/" + a
			out, err = runOut(t, NewDeleteCmd(), original, "--region", testRegion, "--yes")
			t.Log(out)
			require.Error(t, err, "the original's delete went on with the copy there:\n%s", out)
			assert.Contains(t, err.Error(), copyID2514)
			assert.NotEmpty(t, e.keys(t, "x/uploads/"+a), "the refused delete removed the original's")
			e.deleteKeys(t, e.keys(t, "x/uploads/"+copyID2514)...)
			out, err = runOut(t, NewDatasetCmd(), "prune", base, "--dataset-id", ds, "--keep-last", "1", "--dry-run",
				"--region", testRegion)
			t.Log(out)
			require.NoError(t, err, "prune is refused with the copy removed:\n%s", out)
			out, err = runOut(t, NewDeleteCmd(), original, "--region", testRegion, "--yes")
			t.Log(out)
			require.NoError(t, err, "the original's delete is refused with the copy removed:\n%s", out)
			assert.Empty(t, e.keys(t, "x/uploads/"+a), "the original's delete left its objects")
		})
	}
}
