//go:build integration

package cmd

import (
	"bytes"
	"context"
	"os"
	"path"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/lifecycle"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// The #2143 pins hold a direct upload to s3://b//x//y as a release before
// v0.44.0 stored it, with its files under /x/y/uploads/<id>/. The emulator
// stores a body at the key with its leading "/" dropped and its "//"
// collapsed (#2142), so /x/y/…, x/y/…, /x//y/… and x//y/… share one, and in
// an unversioned bucket a delete of one spelling deletes the others: a pin
// that held two of them could pass or fail for that reason. Each pin runs in
// a versioned bucket, which keeps existence, tags and deletes per exact key,
// and holds one spelling of each key: rootedCleaned2143 moves each object
// (read, delete, store again with the same body), and checks that a HEAD of
// each file's other spelling, and a listing of x/y/ and of the root the
// manifest isn't in, find nothing. No pin stores two bodies at keys that
// collapse alike.

// files2143 is the source the #2143 pins upload.
var files2143 = map[string]string{"a.txt": "cargoship-test 2143 a\n", "d/b.txt": "cargoship-test 2143 b\n"}

// rootedCleaned2143 lays direct upload id, which this build stored under
// x//y, out as a release before v0.44.0 stored one to s3://b//x//y, and
// returns the keys of its files. Such a release kept the slash after the
// bucket, so it recorded the prefix "/x//y" (parseS3Destination in git show
// v0.43.1:cmd/cargoship/cmd/upload.go), and keyed each file as
// DirectUploaderStage.buildS3Key did, with path.Join, which keeps the
// leading slash and collapses the "//": path.Join(prefix, "uploads", id,
// path) in v0.43.1 (git show v0.43.1:pkg/pipeline/direct_uploader.go), and
// path.Join(prefix, "uploads", id, "files", path) from v0.44.0 to v0.51.1
// (git show v0.44.0:pkg/pipeline/direct_uploader.go). It recorded each key as
// it stored it.
//
// v0.43.1 stored the manifest under the prefix as recorded, at
// /x//y/uploads/<id>/ (fmt.Sprintf("%s/uploads/%s/%s", m.Prefix, …) in git
// show v0.43.1:pkg/manifest/manifest.go), so nothing else is there. With
// resumed, it is laid out as a v0.44.0–v0.51.1 resume of a state v0.43.1
// saved leaves it, which #2132's readers take for the shape of
// rootUpload's: the files under "files/", and the manifest under
// x//y/uploads/<id>/, with nothing under /x//y/uploads/<id>/.
//
// Each object is read, deleted and stored again, so the bucket never holds
// two spellings of one (#2142).
func (e *uploadEmulator) rootedCleaned2143(t *testing.T, id string, resumed bool) []string {
	t.Helper()
	ctx := context.Background()
	const prefix, recorded = "x//y", "/x//y"
	m, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, id)
	require.NoError(t, err)
	require.True(t, m.IsDirectUpload())
	files := manifest.UploadKey(prefix, id, "files/")
	var stored []string
	for i := range m.Files {
		f := &m.Files[i]
		rel, ok := strings.CutPrefix(f.S3Key, files)
		require.True(t, ok, "this build stores %s under %s", f.S3Key, files)
		key := path.Join(recorded, "uploads", id, rel)
		if resumed {
			key = path.Join(recorded, "uploads", id, "files", rel)
		}
		body := e.objectBody(t, f.S3Key)
		e.deleteKeys(t, f.S3Key)
		_, err := e.s3.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(key),
			Body: bytes.NewReader(body)})
		require.NoError(t, err)
		for _, other := range []string{key[1:], f.S3Key} {
			_, err = e.s3.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(other)})
			require.True(t, manifest.IsNotFound(err), "the emulator serves %s from %s (#2142): %v", other, key, err)
		}
		f.S3Key = key
		stored = append(stored, key)
	}
	m.Prefix = recorded
	if !resumed {
		m.Version = "2.2" // as v0.43.1 wrote it
	}
	require.NoError(t, m.UploadToS3(ctx, e.s3, true))
	// The manifest's root as stored, and the other spelling of it, which
	// holds nothing (#2142).
	at, other := prefix, recorded
	if !resumed {
		e.rootObject(t, manifest.UploadKey(prefix, id, manifest.ManifestFileNameGZ))
		at, other = recorded, prefix
	}
	require.NotEmpty(t, e.keys(t, at+"/uploads/"+id), "the manifest is under %s", at)
	require.Empty(t, e.keys(t, other+"/uploads/"+id), "the emulator lists the manifest under %s as under %s (#2142)", at, other)
	require.Empty(t, e.keys(t, "x/y"), "the emulator lists the files under /x/y as under x/y (#2142)")
	return stored
}

// state2143 is every key under each spelling of x//y, for a check that a
// command wrote and deleted nothing.
func (e *uploadEmulator) state2143(t *testing.T) []string {
	t.Helper()
	var keys []string
	for _, p := range []string{"x//y", "/x//y", "x/y", "/x/y"} {
		keys = append(keys, e.keys(t, p)...)
	}
	return keys
}

// TestRestore_ARootedDirectUploadWhosePrefixPathJoinCleans pins #2143. A
// direct upload a release before v0.44.0 stored for s3://b//x//y records
// the prefix "/x//y", and its files are under /x/y/uploads/<id>/, where
// path.Join put them. #2132's readers resolved each file's key under the
// prefix cleaned, x/y/uploads/<id>/, with no alternate there, so info and
// verify found the files missing, and restore and verify --deep failed with
// NoSuchKey. The second layout, a v0.44.0–v0.51.1 resume's, with nothing
// under /x//y/uploads/<id>/, was taken for a moved upload too. They read the
// files where they are now, by either spelling of the URL, and write
// nothing.
func TestRestore_ARootedDirectUploadWhosePrefixPathJoinCleans(t *testing.T) {
	for _, tc := range []struct {
		name    string
		resumed bool
	}{
		{name: "v0.43.1"},
		{name: "a v0.44.0–v0.51.1 resume of its state", resumed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newVersionedUploadEmulator(t)
			src := writeSourceTree(t, files2143)
			id := e.uploadedIDWith(t, src, "x//y", "--force-direct-upload")
			t.Logf("stored %v", e.rootedCleaned2143(t, id, tc.resumed))
			before := e.state2143(t)

			for _, url := range []string{"s3://" + e.bucket + "//x//y/uploads/" + id, "s3://" + e.bucket + "/x//y/uploads/" + id} {
				out, err := runOut(t, NewInfoCmd(), url, "--region", testRegion)
				require.NoError(t, err, "info %s:\n%s", url, out)
				out, err = runOut(t, NewVerifyCmd(), url, "--region", testRegion)
				require.NoError(t, err, "verify %s:\n%s", url, out)
				out, err = runOut(t, NewVerifyCmd(), url, "--region", testRegion, "--deep")
				require.NoError(t, err, "verify --deep %s:\n%s", url, out)
				assert.Contains(t, out, "Deep verification PASS", url)
				dest := t.TempDir()
				out, err = runOut(t, NewRestoreCmd(), url, dest, "--region", testRegion, "--all")
				require.NoError(t, err, "restore %s:\n%s", url, out)
				for rel, body := range files2143 {
					got, err := os.ReadFile(findRestored(t, dest, path.Base(rel)))
					require.NoError(t, err, url)
					assert.Equal(t, body, string(got), "%s: %s", url, rel)
				}
			}
			assert.Equal(t, before, e.state2143(t), "the readers wrote nothing")
		})
	}
}

// TestDelete_ARootedDirectUploadWhoseFilesPathJoinStoredApartIsRefused pins
// the gap #2143's comment names. A v0.44.0–v0.51.1 resume of a state v0.43.1
// saved for s3://b//x//y leaves the manifest under x//y/uploads/<id>/,
// recording "/x//y", and the files under /x/y/uploads/<id>/files/, with
// nothing under /x//y/uploads/<id>/. #2139's HeldRooted listed only that
// root, so the upload was taken for a moved one and read under x//y: delete
// removed the manifest, named the files at x/y/uploads/<id>/files/, where
// none is, left them billed, and exited 0, and dataset prune did the same
// to such a version. Both refuse it now, as #2139 refuses every upload held
// rooted (#2141), naming the root that holds the files, and delete nothing.
func TestDelete_ARootedDirectUploadWhoseFilesPathJoinStoredApartIsRefused(t *testing.T) {
	e := newVersionedUploadEmulator(t)
	src := writeSourceTree(t, files2143)
	id := e.uploadedIDWith(t, src, "x//y", "--force-direct-upload")
	e.rootedCleaned2143(t, id, true)
	before := e.state2143(t)

	for _, url := range []string{"s3://" + e.bucket + "//x//y/uploads/" + id, "s3://" + e.bucket + "/x//y/uploads/" + id} {
		out, err := runOut(t, NewDeleteCmd(), url, "--region", testRegion, "--yes")
		require.Error(t, err, "delete %s left the files billed and exited 0:\n%s", url, out)
		t.Log(err)
		assert.Equal(t, ExitError, ExitCode(err), url)
		assert.Contains(t, err.Error(), "refusing to delete upload "+id, url)
		assert.Contains(t, err.Error(), `records the prefix "/x//y"`, url)
		assert.Contains(t, err.Error(), "objects of it are under s3://"+e.bucket+"//x/y/uploads/"+id+"/, where that release "+
			"stored a direct upload's files", url)
		assert.Contains(t, err.Error(), "#2141", url)
		assert.Contains(t, err.Error(), "Nothing was deleted", url)
		assert.Equal(t, before, e.state2143(t), "delete %s deleted nothing", url)
	}
}

// TestDelete_ARootedDirectUploadIsRefusedWhenTheListingOfItsCollapsedRootIsDenied
// is TestDelete_ARootedDirectUploadWhoseFilesPathJoinStoredApartIsRefused
// with S3 denying the second listing HeldRooted makes, of
// /x/y/uploads/<id>/ (#2161 review). The files may be there, so a delete
// refuses, naming the listing that failed, and deletes nothing: taken for
// a moved upload, it would delete the manifest and leave them billed.
func TestDelete_ARootedDirectUploadIsRefusedWhenTheListingOfItsCollapsedRootIsDenied(t *testing.T) {
	e := newVersionedUploadEmulator(t)
	id := e.uploadedIDWith(t, writeSourceTree(t, files2143), "x//y", "--force-direct-upload")
	e.rootedCleaned2143(t, id, true)
	before := e.state2143(t)
	root := "/x/y/uploads/" + id + "/"
	useEndpoint(t, denyingListOf(t, root))

	out, err := runOut(t, NewDeleteCmd(), "s3://"+e.bucket+"/x//y/uploads/"+id, "--region", testRegion, "--yes")
	require.Error(t, err, "delete went on past a listing of %s S3 denied:\n%s", root, out)
	t.Log(err)
	assert.Equal(t, ExitError, ExitCode(err))
	assert.Contains(t, err.Error(), "refusing to delete upload "+id)
	assert.Contains(t, err.Error(), "the listing of where that release stored its objects failed")
	assert.Contains(t, err.Error(), "s3://"+e.bucket+"/"+root)
	assert.Contains(t, err.Error(), "AccessDenied")
	assert.Contains(t, err.Error(), "Nothing was deleted")
	assert.Equal(t, before, e.state2143(t), "nothing was deleted")
}

// TestPrune_ADatasetWithARootedDirectVersionWhoseFilesPathJoinStoredApart
// is TestDelete_ARootedDirectUploadWhoseFilesPathJoinStoredApartIsRefused
// for dataset prune (#2143). Version 1, laid out so, holds old.txt alone,
// which version 2 deletes, so no kept version names it. A prune with
// --keep-last 1 deleted version 1's manifest and its file's key under
// x/y/uploads/<v1>/files/, where none is, left the file billed, and exited
// 0. It refuses now, as #2139 refuses a version held rooted, before anything
// is deleted.
func TestPrune_ADatasetWithARootedDirectVersionWhoseFilesPathJoinStoredApart(t *testing.T) {
	e := newVersionedUploadEmulator(t)
	ctx := context.Background()
	src := writeSourceTree(t, map[string]string{"old.txt": "cargoship-test 2143 old\n"})
	require.NoError(t, runSyncCmd(t, e, src, "x//y", "--track-deletes"))
	v1 := e.newUploadID(t, "x//y")
	require.NoError(t, os.Remove(filepath.Join(src, "old.txt")))
	touchFile(t, src, "new.txt", "cargoship-test 2143 new\n", time.Now().Add(-time.Hour))
	require.NoError(t, runSyncCmd(t, e, src, "x//y", "--track-deletes", "--max-delete-percent", "100"))
	v2 := e.newUploadID(t, "x//y", v1)
	m1, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, "x//y", v1)
	require.NoError(t, err)
	dataset, err := manifest.DatasetIDOf(ctx, m1, nil)
	require.NoError(t, err)
	e.rootedCleaned2143(t, v1, true)
	before := e.state2143(t)

	out, err := runOut(t, NewDatasetCmd(), "prune", "s3://"+e.bucket+"/x//y", "--dataset-id", dataset,
		"--keep-last", "1", "--force", "--region", testRegion)
	require.Error(t, err, "a prune of version %s, held rooted, keeping %s:\n%s", v1, v2, out)
	t.Log(err)
	assert.Contains(t, err.Error(), "refusing to prune dataset "+dataset)
	assert.Contains(t, err.Error(), "version "+v1+" ")
	assert.Contains(t, err.Error(), "s3://"+e.bucket+"//x/y/uploads/"+v1+"/")
	assert.Contains(t, err.Error(), "Nothing was deleted")
	assert.Equal(t, before, e.state2143(t), "nothing was deleted")
}

// TestTagExisting_TagsARootedDirectUploadsFilesWherePathJoinStoredThem pins
// `lifecycle tag-existing` for #2143. It read such an upload's files under
// x/y/uploads/<id>/, failed to tag every one, and exited 1. It tags them
// where they are, under #2088 review H1's binding: not while the root they
// are in holds an upload's manifest, as the root of an upload a release
// before v0.44.0 stored for s3://b//x/y with the same ID does.
func TestTagExisting_TagsARootedDirectUploadsFilesWherePathJoinStoredThem(t *testing.T) {
	for _, tc := range []struct {
		name     string
		manifest bool // a manifest is stored in the root the files are in
	}{
		{name: "no manifest in their root"},
		{name: "a manifest in their root", manifest: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newVersionedUploadEmulator(t)
			src := writeSourceTree(t, files2143)
			id := e.uploadedIDWith(t, src, "x//y", "--force-direct-upload")
			stored := e.rootedCleaned2143(t, id, true)
			if tc.manifest {
				// The emulator would store this body where the upload's own
				// manifest.json under x//y keeps its body (#2142), so the
				// upload must have none.
				require.NotContains(t, e.keys(t, "x//y/uploads/"+id), "x//y/uploads/"+id+"/"+manifest.ManifestFileName)
				e.putObject(t, "/x/y/uploads/"+id+"/"+manifest.ManifestFileName, "cargoship-test 2143")
				require.Empty(t, e.keys(t, "x/y"), "the emulator lists the manifest under /x/y as under x/y (#2142)")
			}

			out, err := e.tagExisting(t, "x//y")
			if tc.manifest {
				require.Error(t, err, out)
				assert.Contains(t, out, "one is stored at /x/y/uploads/"+id+"/", "it names the root")
			} else {
				require.NoError(t, err, out)
			}
			for _, k := range stored {
				_, tagged := e.tags(t, k)[lifecycle.ChunkTagKey]
				assert.Equal(t, !tc.manifest, tagged, "%s is tagged unless an upload's manifest is in its root", k)
			}
		})
	}
}

// TestScuttle_RefusesWhileARootedDirectUploadsFilesAreUnderTheRootPathJoinCollapsed
// pins the #2161 review's scuttle finding. A scuttle of x//y lists only
// x//y/ and, for a direct upload before #2052, x/y/uploads/<id>/
// (cleanedRootsKept, #2135). A v0.44.0–v0.51.1 resume of a state v0.43.1
// saved for s3://b//x//y leaves the files under /x/y/uploads/<id>/files/,
// which is neither, so a scuttle deleted the manifest, named nothing it left,
// closed the upload's budget entry, and exited 0, with the files billed and
// no manifest naming them. It refuses now, in a dry run too, before it asks
// to confirm, naming the root and the scuttle that deletes it, and deletes
// nothing: the entry stays open as it was.
func TestScuttle_RefusesWhileARootedDirectUploadsFilesAreUnderTheRootPathJoinCollapsed(t *testing.T) {
	e := newVersionedUploadEmulator(t)
	deletionStore(t)
	id := e.uploadedIDWith(t, writeSourceTree(t, files2143), "x//y", "--force-direct-upload", "--project", "p")
	e.rootedCleaned2143(t, id, true)
	open := openEntriesOf(t, id)
	require.NotEmpty(t, open, "the upload is billed")
	before := e.state2143(t)
	root := "/x/y/uploads/" + id + "/"

	for _, mode := range []string{"--dry-run", "--force"} {
		out, err := runOut(t, NewScuttleCmd(), "--bucket", e.bucket, "--prefix", "x//y", mode, "--region", testRegion)
		require.Error(t, err, "scuttle %s went on, naming nothing of the files under %s it leaves billed:\n%s", mode, root, out)
		t.Log(err)
		assert.Equal(t, ExitError, ExitCode(err), mode)
		assert.Contains(t, err.Error(), "refusing to scuttle s3://"+e.bucket+"/x//y/", mode)
		assert.Contains(t, err.Error(), "upload "+id+", whose manifest records the prefix \"/x//y\"", mode)
		assert.Contains(t, err.Error(), "objects of it are under s3://"+e.bucket+"/"+root, mode)
		assert.Contains(t, err.Error(), "cargoship scuttle --bucket "+e.bucket+" --prefix "+root, mode)
		assert.Contains(t, err.Error(), "Nothing was deleted", mode)
		assert.NotContains(t, out, "Scuttling", mode)
		assert.Equal(t, before, e.state2143(t), "scuttle %s deleted nothing", mode)
		assert.Equal(t, open, openEntriesOf(t, id), "scuttle %s closed no entry", mode)
	}
}

// rootJoined2161 lays direct upload id, which this build stored under z,
// out as a v0.44.0–v0.51.1 resume of a state v0.43.1 saved for s3://b//x/..
// leaves it, and returns the keys of its files (#2161 review). v0.43.1
// recorded the prefix "/x/.." (parseS3Destination in git show
// v0.43.1:cmd/cargoship/cmd/upload.go), and the resume keyed each file
// path.Join(prefix, "uploads", id, "files", path) (git show
// v0.44.0:pkg/pipeline/direct_uploader.go), which joins "/x/.." to the bucket
// root: /uploads/<id>/files/<path>. It stored the manifest under the prefix
// trimmed, at x/../uploads/<id>/, with nothing under /x/../uploads/<id>/.
//
// The emulator stores a body at the key with its "/" and ".." resolved
// (#2142), so the manifest's body and the files' are at uploads/<id>/…,
// apart by name. The bucket is versioned, so a HEAD of uploads/<id>/… finds
// nothing, as checked.
func (e *uploadEmulator) rootJoined2161(t *testing.T, id string) []string {
	t.Helper()
	ctx := context.Background()
	const prefix, recorded = "z", "/x/.."
	m, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, id)
	require.NoError(t, err)
	require.True(t, m.IsDirectUpload())
	files := manifest.UploadKey(prefix, id, "files/")
	var stored []string
	for i := range m.Files {
		f := &m.Files[i]
		rel, ok := strings.CutPrefix(f.S3Key, files)
		require.True(t, ok, "this build stores %s under %s", f.S3Key, files)
		key := path.Join(recorded, "uploads", id, "files", rel)
		body := e.objectBody(t, f.S3Key)
		e.deleteKeys(t, f.S3Key)
		_, err := e.s3.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(key),
			Body: bytes.NewReader(body)})
		require.NoError(t, err)
		_, err = e.s3.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(key[1:])})
		require.True(t, manifest.IsNotFound(err), "the emulator serves %s from %s (#2142): %v", key[1:], key, err)
		f.S3Key = key
		stored = append(stored, key)
	}
	e.deleteKeys(t, manifest.UploadKey(prefix, id, manifest.ManifestFileNameGZ))
	m.Prefix = recorded
	require.NoError(t, m.UploadToS3(ctx, e.s3, true))
	require.Empty(t, e.keys(t, prefix), "nothing is left under z")
	require.NotEmpty(t, e.keys(t, "x/../uploads/"+id), "the manifest is under x/../uploads/<id>/")
	require.Empty(t, e.keys(t, "/x/../uploads/"+id), "nothing is under /x/../uploads/<id>/")
	require.Empty(t, e.keys(t, "uploads/"+id), "the emulator lists the files under /uploads/ as under uploads/ (#2142)")
	return stored
}

// TestDelete_ARootedDirectUploadPathJoinJoinedToTheBucketRootIsRefused pins
// the #2161 review's "/x/.." finding. path.Join joins that prefix to the
// bucket root, so the files of such a resume are under /uploads/<id>/, a root
// HeldRooted didn't list (rootedCleanedPrefix is "" there): the upload was
// taken for a moved one, and a delete said the files were "Already gone",
// deleted the manifest, left them billed, and exited 0. It refuses now while
// that root holds objects, as for "/x//y", naming it, and deletes nothing.
func TestDelete_ARootedDirectUploadPathJoinJoinedToTheBucketRootIsRefused(t *testing.T) {
	e := newVersionedUploadEmulator(t)
	id := e.uploadedIDWith(t, writeSourceTree(t, files2143), "z", "--force-direct-upload")
	stored := e.rootJoined2161(t, id)
	state := func() []string {
		var keys []string
		for _, p := range []string{"x/..", "/x/..", "uploads", "/uploads"} {
			keys = append(keys, e.keys(t, p)...)
		}
		return keys
	}
	before := state()
	require.Subset(t, before, stored)

	for _, url := range []string{"s3://" + e.bucket + "/x/../uploads/" + id, "s3://" + e.bucket + "//x/../uploads/" + id} {
		out, err := runOut(t, NewDeleteCmd(), url, "--region", testRegion, "--yes")
		require.Error(t, err, "delete %s left the files billed and exited 0:\n%s", url, out)
		t.Log(err)
		assert.Equal(t, ExitError, ExitCode(err), url)
		assert.Contains(t, err.Error(), "refusing to delete upload "+id, url)
		assert.Contains(t, err.Error(), `records the prefix "/x/.."`, url)
		assert.Contains(t, err.Error(), "objects of it are under s3://"+e.bucket+"//uploads/"+id+"/", url)
		assert.Contains(t, err.Error(), "Nothing was deleted", url)
		assert.Equal(t, before, state(), "delete %s deleted nothing", url)
	}
}
