//go:build integration

package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// files2381 is the tree each #2381 test uploads first.
var files2381 = map[string]string{
	"a.txt": "cargoship-test 2381 a\n",
	"b.txt": "cargoship-test 2381 b\n",
	"c.txt": "cargoship-test 2381 c\n",
}

// endpointDirect2381 points the CLI at the emulator again, after a
// sweepEndpointDenying, so the restores that follow the resume read through
// no proxy.
func endpointDirect2381(t *testing.T) {
	t.Helper()
	t.Setenv("AWS_ENDPOINT_URL", substrateURL)
	cargoconfig.ClearGlobalCache()
}

// namedKeysStored2381 checks that every object m names, read from prefix,
// is still stored.
func (e *uploadEmulator) namedKeysStored2381(t *testing.T, m *manifest.Manifest, prefix string) {
	t.Helper()
	keys := manifest.OwnObjectKeys(m, prefix)
	require.NotEmpty(t, keys)
	for _, k := range keys {
		_, err := e.s3.HeadObject(context.Background(), &s3.HeadObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(k)})
		var nf *types.NotFound
		if errors.As(err, &nf) {
			assert.Fail(t, "an object the kept version names is gone", "%s (upload %s)", k, m.UploadID)
			continue
		}
		require.NoError(t, err, k)
	}
}

// pruned2381 is a dataset of two versions under prefix, A and B, of which
// `dataset prune --keep-last 1` removed A's manifest and kept A's objects
// that B, which it compacted, names; and the source tree it was synced from.
// finalA is A's final manifest object as it was stored before the prune.
type pruned2381 struct {
	src, a, b string
	kept      *manifest.Manifest
	want      map[string]string // what B restores
	finalA    []byte
}

// prunedPair2381 lays out a pruned2381 under prefix, synced with args.
func (e *uploadEmulator) prunedPair2381(t *testing.T, prefix string, args ...string) pruned2381 {
	t.Helper()
	ctx := context.Background()
	want := map[string]string{}
	for k, v := range files2381 {
		want[k] = v
	}
	src := writeSourceTree(t, want)
	require.NoError(t, e.sync(t, src, prefix, args...))
	want["c.txt"] = "cargoship-test 2381 c, v2\n"
	touchFile(t, src, "c.txt", want["c.txt"], time.Now().Add(10*time.Minute))
	require.NoError(t, e.sync(t, src, prefix, args...))
	vs := deletionTestVersions(t, e, prefix)
	require.Len(t, vs, 2)
	a, b := vs[0].UploadID, vs[1].UploadID
	got, err := e.s3.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(e.bucket),
		Key: aws.String(manifest.UploadKey(prefix, a, manifest.ManifestFileNameGZ))})
	require.NoError(t, err)
	finalA, err := io.ReadAll(got.Body)
	_ = got.Body.Close()
	require.NoError(t, err)
	dataset, err := manifest.DatasetIDOf(ctx, vs[0], nil)
	require.NoError(t, err)
	out, err := runOut(t, NewDatasetCmd(), "prune", "s3://"+e.bucket+"/"+prefix, "--dataset-id", dataset,
		"--keep-last", "1", "--force", "--region", testRegion)
	require.NoError(t, err, out)
	require.Contains(t, out, "Compacted upload "+b)
	kept, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, b)
	require.NoError(t, err)
	require.NotEmpty(t, manifest.OwnObjectKeys(kept, prefix))
	require.True(t, slices.ContainsFunc(manifest.OwnObjectKeys(kept, prefix), func(k string) bool {
		return strings.HasPrefix(k, manifest.UploadKey(prefix, a, ""))
	}), "the compacted %s names objects %s stored", b, a)
	require.Equal(t, want, restoredTree(t, e, prefix, b))
	return pruned2381{src: src, a: a, b: b, kept: kept, want: want, finalA: finalA}
}

// resumeAsHostWithoutState2381 runs `create upload --resume --upload-id` of
// the pruned version A, as a host without A's state would, of a tree that no
// longer has b.txt and has another a.txt, with every listed object dated
// long before the resume, so its sweep's cutoff keeps nothing for its date.
// It returns the keys under prefix before, and the command's error.
func (e *uploadEmulator) resumeAsHostWithoutState2381(t *testing.T, prefix string, d pruned2381) ([]string, error) {
	t.Helper()
	require.NoError(t, resume.DeleteState(d.a))
	require.NoError(t, os.Remove(filepath.Join(d.src, "b.txt")))
	touchFile(t, d.src, "a.txt", "cargoship-test 2381 a, changed\n", time.Now().Add(20*time.Minute))
	sweepEndpointDenying(t, "2026-01-01T00:00:00.000Z", func(*http.Request) bool { return false })
	before := e.keys(t, prefix)
	out, err := e.createUpload(t, d.src, "--prefix", prefix, "--resume", "--upload-id", d.a)
	endpointDirect2381(t)
	t.Log(out)
	return before, err
}

// TestCreateUploadResume_APrunedVersionsIDLeavesWhatAKeptVersionNames pins
// #2381's first route. dataset prune removed version A's manifest and kept
// A's objects that the version it compacted, B, names. `create upload
// --resume --upload-id A` on a host without A's state found no manifest for
// A, so it ran as a new upload under A's ID: its sweep deleted A's file that
// its own manifest doesn't name, which B names, and it stored a changed file,
// or a chunk, over A's object at the same key. B no longer restored. Such a
// resume is refused now, before it stores anything.
//
// Review: a prune before v0.52.0 left A's partial manifest (#2004), and then
// the resume resumed A as interrupted: it stored the changed a.txt over A's
// object that B names, and deleted A's b.txt, which B names too, as a file
// it replaced (deleteReplaced). That is refused now too.
func TestCreateUploadResume_APrunedVersionsIDLeavesWhatAKeptVersionNames(t *testing.T) {
	for _, tc := range []struct {
		name    string
		args    []string
		partial bool // A's manifest is left as its partial manifest
	}{
		{name: "direct"},
		{name: "chunked", args: []string{"--shard-count", "4"}},
		{name: "direct, its partial manifest left", partial: true},
		{name: "chunked, its partial manifest left", args: []string{"--shard-count", "4"}, partial: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			prefix := fmt.Sprintf("resume-pruned-2381-%d", time.Now().UnixNano())
			d := e.prunedPair2381(t, prefix, tc.args...)
			stored := "none of its manifests is stored under"
			if tc.partial {
				// As a prune before v0.52.0 left it: the manifest A was
				// interrupted with last, which named what it had stored.
				e.storeUnder(t, prefix, d.a, manifest.PartialManifestFileNameGZ, d.finalA)
				stored = "its partial manifest is stored under"
			}
			before, err := e.resumeAsHostWithoutState2381(t, prefix, d)
			require.Error(t, err, "the resume of a pruned version's ID is refused")
			assert.Contains(t, err.Error(), "refusing to resume upload "+d.a+": "+stored+" s3://"+e.bucket+"/"+prefix+
				"/uploads/, but upload "+d.b+" names ")
			assert.Contains(t, err.Error(), "`cargoship dataset prune` removed its ")
			assert.Contains(t, err.Error(), "start a new upload instead, without --resume and --upload-id")
			assert.ElementsMatch(t, before, e.keys(t, prefix), "the refused resume stored and deleted nothing")

			e.namedKeysStored2381(t, d.kept, prefix)
			assert.Equal(t, d.want, restoredTree(t, e, prefix, d.b), "the kept version restores what it recorded")
		})
	}
}

// TestResume_AnEncryptedManifestUnderThePrefixIsReadWithKMS pins #2381
// review item 1. A plaintext resume held no KMS client, so every
// --encrypt-manifest manifest under its prefix was unreadable to it: a
// resume with no partial manifest of its own was refused, as one whose
// dataset holds a manifest it can't read is, and fixing access couldn't help,
// as the caller could decrypt it; with the partial-manifest check, every
// resume would be. It reads them with a KMS client now, whatever its
// upload's encryption.
func TestResume_AnEncryptedManifestUnderThePrefixIsReadWithKMS(t *testing.T) {
	e := newUploadEmulator(t)
	prefix := fmt.Sprintf("resume-encrypted-2381-%d", time.Now().UnixNano())
	other := writeSourceTree(t, map[string]string{"o.txt": "cargoship-test 2381 another tree\n"})
	require.NoError(t, e.sync(t, other, prefix, "--kms-key-id", e.newKey(t), "--encrypt-manifest"))
	require.True(t, slices.ContainsFunc(e.keys(t, prefix), func(k string) bool {
		return strings.HasSuffix(k, "/"+manifest.EncryptedManifestFileNameGZ)
	}), "the prefix holds an encrypted manifest")
	// The refusal, or the sweep's warning, and a resume's with a partial
	// manifest.
	unread := []string{"couldn't all be read", "Could not read the manifests"}

	t.Run("create upload --resume of a new ID", func(t *testing.T) {
		src := writeSourceTree(t, files2381)
		id := fmt.Sprintf("20261214-%016x", time.Now().UnixNano())
		t.Cleanup(func() { _ = resume.RemoveStateAsAsked(id) })
		out, err := e.createUpload(t, src, "--prefix", prefix, "--resume", "--upload-id", id)
		require.NoError(t, err, out)
		for _, u := range unread {
			assert.NotContains(t, out, u)
		}
		assert.Equal(t, snapshotTree(t, src), restoredTree(t, e, prefix, id))
	})

	t.Run("cargoship resume, stopped before its first partial save", func(t *testing.T) {
		src := writeSourceTree(t, files2052)
		id := fmt.Sprintf("20261214-%016x", time.Now().UnixNano())
		e.saveInterruptedState(t, src, prefix, id, resume.TransferModeDirect)
		var out string
		var err error
		stderr := captureStderr(t, func() { out, err = runResumeCmd(t, id) })
		require.NoError(t, err, out+stderr)
		for _, u := range unread {
			assert.NotContains(t, out+stderr, u)
		}
		assert.Equal(t, snapshotTree(t, src), restoredTree(t, e, prefix, id))
	})

	t.Run("cargoship resume, with its partial manifest", func(t *testing.T) {
		src := writeSourceTree(t, files2052)
		id := fmt.Sprintf("20261214-%016x", time.Now().UnixNano())
		e.interruptedWithKeys(t, src, prefix, id, map[string]string{"a.txt": manifest.UploadKey(prefix, id, "files/a.txt"),
			"b.txt": manifest.UploadKey(prefix, id, "files/b.txt")}, true)
		var out string
		var err error
		stderr := captureStderr(t, func() { out, err = runResumeCmd(t, id) })
		require.NoError(t, err, out+stderr)
		for _, u := range unread {
			assert.NotContains(t, out+stderr, u)
		}
		assert.Equal(t, snapshotTree(t, src), restoredTree(t, e, prefix, id))
	})

	// Review round 2: `upload --resume` gives the pipeline the read client
	// too.
	t.Run("upload --resume, with its partial manifest", func(t *testing.T) {
		src := writeSourceTree(t, files2052)
		id := fmt.Sprintf("20261214-%016x", time.Now().UnixNano())
		e.interruptedWithKeys(t, src, prefix, id, map[string]string{"a.txt": manifest.UploadKey(prefix, id, "files/a.txt"),
			"b.txt": manifest.UploadKey(prefix, id, "files/b.txt")}, true)
		var out string
		var err error
		stderr := captureStderr(t, func() { out, err = e.upload(t, src, prefix, "--resume") })
		require.NoError(t, err, out+stderr)
		for _, u := range unread {
			assert.NotContains(t, out+stderr, u)
		}
		assert.Equal(t, snapshotTree(t, src), restoredTree(t, e, prefix, id))
	})
}

// TestResume_ReadsTheOtherManifestsOnce pins #2381 review round 2: a resume
// reads the manifests of the other uploads under its prefix once, as it
// starts, for its check and for its sweep (Pipeline.names), one GET each,
// though its sweep has an object to take.
func TestResume_ReadsTheOtherManifestsOnce(t *testing.T) {
	e := newUploadEmulator(t)
	prefix := fmt.Sprintf("resume-read-once-2381-%d", time.Now().UnixNano())
	other := writeSourceTree(t, map[string]string{"o.txt": "cargoship-test 2381 another tree\n"})
	require.NoError(t, e.sync(t, other, prefix))
	var named string
	for _, k := range e.keys(t, prefix) {
		if strings.HasSuffix(k, "/"+manifest.ManifestFileNameGZ) {
			named = k
		}
	}
	require.NotEmpty(t, named, "the other upload's manifest")

	src := writeSourceTree(t, files2052)
	id := fmt.Sprintf("20261214-%016x", time.Now().UnixNano())
	e.interruptedWithKeys(t, src, prefix, id, map[string]string{"a.txt": manifest.UploadKey(prefix, id, "files/a.txt"),
		"b.txt": manifest.UploadKey(prefix, id, "files/b.txt")}, true)
	left := manifest.UploadKey(prefix, id, "files/stopped.txt") // a stopped run's, after its last save
	e.putKey(t, left, "cargoship-test 2381 a stopped run's file")
	var mu sync.Mutex
	gets := 0
	sweepEndpointDenying(t, "2026-01-01T00:00:00.000Z", func(r *http.Request) bool {
		if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/"+named) {
			mu.Lock()
			gets++
			mu.Unlock()
		}
		return false
	})
	var out string
	var err error
	stderr := captureStderr(t, func() { out, err = runResumeCmd(t, id) })
	endpointDirect2381(t)
	require.NoError(t, err, out+stderr)
	assert.False(t, e.holds(t, left), "the sweep takes the stopped run's file:\n%s", stderr)
	mu.Lock()
	defer mu.Unlock()
	assert.Equal(t, 1, gets, "the other upload's manifest is read once")
}

// TestCreateUploadResume_AnotherSpellingOfThePrefixLeavesTheCompletedUpload
// pins #2381's second route. A completed upload's ID, resumed with
// --upload-id under another spelling of its prefix on a host without its
// state, passed the check that refuses resuming a completed upload, which
// looked only under the prefix as this run spells it:
//   - forward: a direct upload to x//y before #2052 stored its files under
//     x/y/uploads/<id>/files/ and its manifest under x//y. The resume to x/y
//     stored its own files there, over the completed upload's of the same
//     path, and its sweep deleted those it doesn't name.
//   - reverse: an upload to x/y, resumed to x//y. The resume stored its files
//     and its manifest under x//y, which a store that maps keys onto a
//     filesystem, as Substrate does, holds as the completed upload's: its
//     manifest no longer read.
//   - review round 2: an upload to top/y/., resumed to top/y, and one to
//     top/., resumed to top, a prefix of one segment. Neither was checked,
//     as no spelling had a "/." after it: the resume deleted a file the
//     completed manifest names and stored over another, and that manifest no
//     longer read.
//
// Each is refused now, before it stores anything.
func TestCreateUploadResume_AnotherSpellingOfThePrefixLeavesTheCompletedUpload(t *testing.T) {
	for _, tc := range []struct {
		name           string
		stored, resume string // the completed upload's prefix and the resume's, under top
		before2052     bool
	}{
		{name: "forward", stored: "//y", resume: "/y", before2052: true},
		{name: "reverse", stored: "/y", resume: "//y"},
		{name: "a trailing dot", stored: "/y/.", resume: "/y"},
		{name: "a trailing dot after one segment", stored: "/.", resume: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			ctx := context.Background()
			top := fmt.Sprintf("resume-spelling-2381-%s-%d", tc.name, time.Now().UnixNano())
			stored := top + tc.stored
			src := writeSourceTree(t, files2381)
			z := e.uploadedIDWith(t, src, stored, "--force-direct-upload")
			if tc.before2052 {
				e.asBeforeTheFix2052(t, stored, z)
			}
			completed, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, stored, z)
			require.NoError(t, err)
			require.Equal(t, files2381, restoredTree(t, e, stored, z))

			require.NoError(t, resume.DeleteState(z))
			require.NoError(t, os.Remove(filepath.Join(src, "b.txt")))
			touchFile(t, src, "a.txt", "cargoship-test 2381 a, changed\n", time.Now().Add(20*time.Minute))
			sweepEndpointDenying(t, "2026-01-01T00:00:00.000Z", func(*http.Request) bool { return false })
			before := e.keys(t, top)
			out, err := e.createUpload(t, src, "--prefix", top+tc.resume, "--resume", "--upload-id", z)
			endpointDirect2381(t)
			require.Error(t, err, "the resume under another spelling is refused:\n%s", out)
			assert.Contains(t, err.Error(), "refusing to resume upload "+z+" under s3://"+e.bucket+"/"+top+tc.resume+
				": it is complete under s3://"+e.bucket+"/"+stored+", another spelling of this prefix")
			assert.Contains(t, err.Error(), "its manifest is s3://"+e.bucket+"/"+manifest.UploadKey(stored, z, manifest.ManifestFileNameGZ))
			assert.ElementsMatch(t, before, e.keys(t, top), "the refused resume stored and deleted nothing")

			e.namedKeysStored2381(t, completed, stored)
			assert.Equal(t, files2381, restoredTree(t, e, stored, z), "the completed upload restores what it recorded")
		})
	}
}

// TestCreateUploadResume_ManifestsItCantReadRefuseAResumeWithNoneOfItsOwn
// pins #2381's refusal when it can't tell: a resume under an ID with neither
// a final nor a partial manifest stored reads the other manifests of the
// dataset for one that names an object stored under that ID. One it can't
// read may, so the resume is refused before it stores anything. A run with
// no partial manifest stored little or nothing.
func TestCreateUploadResume_ManifestsItCantReadRefuseAResumeWithNoneOfItsOwn(t *testing.T) {
	e := newUploadEmulator(t)
	prefix := fmt.Sprintf("resume-unreadable-2381-%d", time.Now().UnixNano())
	src := writeSourceTree(t, files2381)
	bad := manifest.UploadKey(prefix, "20261214-00000000000000dd", manifest.ManifestFileNameGZ)
	_, err := e.s3.PutObject(context.Background(), &s3.PutObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(bad),
		Body: strings.NewReader("not a manifest")})
	require.NoError(t, err)
	id := fmt.Sprintf("20261214-%016x", time.Now().UnixNano())
	before := e.keys(t, prefix)
	out, err := e.createUpload(t, src, "--prefix", prefix, "--resume", "--upload-id", id)
	require.Error(t, err, out)
	assert.Contains(t, err.Error(), "refusing to resume upload "+id+": none of its manifests is stored under s3://"+
		e.bucket+"/"+prefix+"/uploads/, and the manifests stored there couldn't all be read")
	assert.Contains(t, err.Error(), "read the manifest of upload 20261214-00000000000000dd: ")
	assert.ElementsMatch(t, before, e.keys(t, prefix), "the refused resume stored nothing")
}
