//go:build integration

package cmd

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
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

// TestCreateUploadResume_APrunedVersionsIDLeavesWhatAKeptVersionNames pins
// #2381's first route. dataset prune removed version A's manifest and kept
// A's objects that the version it compacted, B, names. `create upload
// --resume --upload-id A` on a host without A's state found no manifest for
// A, so it ran as a new upload under A's ID: its sweep deleted A's file that
// its own manifest doesn't name, which B names, and it stored a changed file,
// or a chunk, over A's object at the same key. B no longer restored. Such a
// resume is refused now, before it stores anything.
func TestCreateUploadResume_APrunedVersionsIDLeavesWhatAKeptVersionNames(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
	}{
		{"direct", nil},
		{"chunked", []string{"--shard-count", "4"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			ctx := context.Background()
			prefix := fmt.Sprintf("resume-pruned-2381-%s-%d", tc.name, time.Now().UnixNano())
			want := map[string]string{}
			for k, v := range files2381 {
				want[k] = v
			}
			src := writeSourceTree(t, want)
			require.NoError(t, e.sync(t, src, prefix, tc.args...))
			want["c.txt"] = "cargoship-test 2381 c, v2\n"
			touchFile(t, src, "c.txt", want["c.txt"], time.Now().Add(10*time.Minute))
			require.NoError(t, e.sync(t, src, prefix, tc.args...))
			vs := deletionTestVersions(t, e, prefix)
			require.Len(t, vs, 2)
			a, b := vs[0].UploadID, vs[1].UploadID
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

			// A host without A's state, and a tree that no longer has b.txt
			// and has another a.txt.
			require.NoError(t, resume.DeleteState(a))
			require.NoError(t, os.Remove(filepath.Join(src, "b.txt")))
			touchFile(t, src, "a.txt", "cargoship-test 2381 a, changed\n", time.Now().Add(20*time.Minute))
			// Every listed object dated long before the resume, so its
			// sweep's cutoff keeps nothing for its date.
			sweepEndpointDenying(t, "2026-01-01T00:00:00.000Z", func(*http.Request) bool { return false })
			before := e.keys(t, prefix)
			out, err = e.createUpload(t, src, "--prefix", prefix, "--resume", "--upload-id", a)
			endpointDirect2381(t)
			require.Error(t, err, "the resume of a pruned version's ID is refused:\n%s", out)
			assert.Contains(t, err.Error(), "refusing to resume upload "+a+": none of its manifests is stored under s3://"+
				e.bucket+"/"+prefix+"/uploads/, but upload "+b+" names ")
			assert.Contains(t, err.Error(), "`cargoship dataset prune` removed its manifest")
			assert.Contains(t, err.Error(), "start a new upload instead, without --resume and --upload-id")
			assert.ElementsMatch(t, before, e.keys(t, prefix), "the refused resume stored and deleted nothing")

			e.namedKeysStored2381(t, kept, prefix)
			assert.Equal(t, want, restoredTree(t, e, prefix, b), "the kept version restores what it recorded")
		})
	}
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
