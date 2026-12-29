//go:build integration

package cmd

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// The #2545 delete pins run in a versioned bucket, which the emulator needed
// before v0.136.0 to keep "/k" and "k" apart (#2142); it keeps them apart in
// any bucket now, as S3 does.

// rootSlashUpload2545 makes upload id, which this build stored under prefix,
// one a sync before v0.44.0 stored for s3://b//prefix/, typed with the
// trailing slash (#2545): every object of it, its manifest too, under
// /prefix//uploads/<id>/, and its manifest records the prefix "/prefix/",
// with each key under prefix/uploads/<id>/ as that sync keyed it. v0.43.1's
// rooted-slash-sync fixture holds that layout.
func (e *uploadEmulator) rootSlashUpload2545(t *testing.T, prefix, id string) {
	t.Helper()
	ctx := context.Background()
	m, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, id)
	require.NoError(t, err)
	own := prefix + "/uploads/" + id + "/"
	slashed := func(k string) string {
		if rest, ok := strings.CutPrefix(k, own); ok {
			return "/" + prefix + "//uploads/" + id + "/" + rest
		}
		return k
	}
	for i := range m.Files {
		m.Files[i].S3Key = slashed(m.Files[i].S3Key)
	}
	for i := range m.Chunks {
		m.Chunks[i].S3Key = slashed(m.Chunks[i].S3Key)
	}
	for i := range m.Shards {
		for j := range m.Shards[i].ChunkKeys {
			m.Shards[i].ChunkKeys[j] = slashed(m.Shards[i].ChunkKeys[j])
		}
	}
	m.Prefix = "/" + prefix + "/"
	require.NoError(t, m.UploadToS3(ctx, e.s3, true))
	at := strings.TrimSuffix(own, "/") // e.keys lists under at + "/"
	moved := e.keys(t, at)
	require.NotEmpty(t, moved)
	for _, k := range moved {
		body := e.objectBody(t, k)
		e.deleteKeys(t, k)
		e.put2141(t, slashed(k), body)
	}
	require.Empty(t, e.keys(t, at), "nothing of it is at the current location")
	require.Len(t, e.keys(t, "/"+prefix+"//uploads/"+id), len(moved))
}

// TestDelete_AVersionStoredForTheTrailingSlashThatBuildsOnTheUploadIsRefused
// pins the guard of #2545. A version a sync before v0.44.0 stored for
// s3://b//x/ is under /x//uploads/<id>/, manifest and all. delete's guard
// listed x/uploads/, x//uploads/ and /x/uploads/ (#2141), and not there, so it
// didn't see such a version built on the one deleted, and the delete stranded
// it. It is a dependent now, and the delete is refused, nothing deleted. The
// newest version, which nothing builds on, is deleted whole, and its parent
// still restores.
//
// The first case is a parent that sync stored there too, which delete
// couldn't read at all: it said no manifest of it was stored. The second is
// a parent stored for s3://b/x before v0.51.0, format 2.2, as #2141's guard
// pin has it.
func TestDelete_AVersionStoredForTheTrailingSlashThatBuildsOnTheUploadIsRefused(t *testing.T) {
	for _, parentSlashed := range []bool{true, false} {
		name := "both stored for s3://b//x/"
		if !parentSlashed {
			name = "the parent stored for s3://b/x before v0.51.0"
		}
		t.Run(name, func(t *testing.T) {
			e := newVersionedUploadEmulator(t)
			want := map[string]string{"old.txt": "cargoship-test 2545 old\n"}
			src := writeSourceTree(t, want)
			args := []string{"--direct-upload=false"}
			_, err := e.upload(t, src, "x", args...)
			require.NoError(t, err)
			v1 := e.newUploadID(t, "x")
			touchFile(t, src, "new.txt", "cargoship-test 2545 new\n", time.Now().Add(-time.Hour))
			_, err = e.upload(t, src, "x", append(args, "--incremental", "--prev-manifest", e.prevManifestFile(t, "x", v1))...)
			require.NoError(t, err)
			v2 := e.newUploadID(t, "x", v1)
			if parentSlashed {
				e.rootSlashUpload2545(t, "x", v1)
			} else {
				e.formatBefore2141(t, "x", v1)
			}
			e.rootSlashUpload2545(t, "x", v2)
			before := e.bucketState(t, "x")

			out, err := runOut(t, NewDeleteCmd(), "s3://"+e.bucket+"/x/uploads/"+v1, "--region", testRegion, "--yes")
			require.Error(t, err, "the delete of the version %s builds on:\n%s", v2, out)
			t.Log(err)
			assert.Equal(t, ExitError, ExitCode(err))
			assert.Contains(t, err.Error(), "refusing to delete "+v1+": 1 dependent upload(s) ("+v2+") would be stranded")
			assert.Equal(t, before, e.bucketState(t, "x"), "nothing was deleted")

			out, err = runOut(t, NewDeleteCmd(), "s3://"+e.bucket+"/x/uploads/"+v2, "--region", testRegion, "--yes")
			require.NoError(t, err, "the delete of the newest version:\n%s", out)
			assert.Contains(t, out, "Deletion complete!")
			assert.Empty(t, e.keys(t, "/x//uploads/"+v2), "every object under /x//uploads/%s/ is deleted", v2)
			dest := t.TempDir()
			out, err = runOut(t, NewRestoreCmd(), "s3://"+e.bucket+"/x/uploads/"+v1, dest, "--region", testRegion, "--all")
			require.NoError(t, err, "the parent still restores:\n%s", out)
			got, err := os.ReadFile(findRestored(t, dest, "old.txt"))
			require.NoError(t, err)
			assert.Equal(t, want["old.txt"], string(got))
		})
	}
}

// TestDelete_AnUploadWithNoManifestStoredForTheTrailingSlashIsRefused pins
// the probe of #2545: a sync before v0.44.0 to s3://b//x/ that stopped left
// its chunks and its partial manifest under /x//uploads/<id>/, and nothing
// under x/. delete looked under x/uploads/<id>/ and /x/uploads/<id>/ (#2472
// review, I1), said nothing of the upload was stored, and named no place to
// look. It refuses now, naming where that sync stored it, and deletes
// nothing, as it refuses one under /x/uploads/<id>/.
func TestDelete_AnUploadWithNoManifestStoredForTheTrailingSlashIsRefused(t *testing.T) {
	e := newVersionedUploadEmulator(t)
	const id = "20261217-25450001"
	root := "/x//uploads/" + id + "/"
	for _, k := range []string{root + manifest.PartialManifestFileNameGZ, root + "shard-0/chunk-0.tar.zst"} {
		e.put2141(t, k, []byte("cargoship-test 2545 "+k))
	}
	before := e.bucketState(t, "x")

	out, err := runOut(t, NewDeleteCmd(), "s3://"+e.bucket+"/x/uploads/"+id, "--region", testRegion, "--yes")
	require.Error(t, err, "delete:\n%s", out)
	t.Log(err)
	assert.Contains(t, err.Error(), "refusing to delete upload "+id+": it has no manifest, and objects of it are under s3://"+
		e.bucket+"/"+root+", where a release before v0.52.0 stored an upload to s3://"+e.bucket+"//x/.")
	assert.Equal(t, before, e.bucketState(t, "x"), "nothing was deleted")
}

// TestDelete_AbortsAMultipartUploadOpenUnderTheSlashRoot pins the multipart
// side of #2545 for an upload with no manifest. A sync before v0.44.0 to
// s3://b//x/ that stopped while storing a chunk left its multipart upload
// open under /x//uploads/<id>/, billed; delete listed those under
// x/uploads/<id>/ and /x/uploads/<id>/ (#2484), so it never aborted that
// one. It does now, and it lists each root on its own: a refused listing
// under /x//uploads/<id>/ doesn't keep one under /x/uploads/<id>/ from being
// aborted, nor go unnamed beside the result (#2988 review, round 4: as a
// note, as the upload's ID has the shape each release since v0.51.0 makes).
func TestDelete_AbortsAMultipartUploadOpenUnderTheSlashRoot(t *testing.T) {
	for _, tc := range []struct {
		name    string
		key     func(id string) string // the open multipart upload's
		deny    deny2511
		refused string // the root whose listing is refused, named beside the result
	}{
		{"open under /x//uploads/<id>/", func(id string) string {
			return "/x//uploads/" + id + "/shard-3/chunk-in-flight.tar.zst"
		}, deny2511{}, ""},
		{"open under /x/uploads/<id>/, the listing under /x//uploads/<id>/ refused", rootedMPU2484, deny2511{slash: true},
			"/x//uploads/"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newVersionedUploadEmulator(t)
			src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 2545 a\n"})
			_, err := e.upload(t, src, "x", "--direct-upload=false")
			require.NoError(t, err)
			id := e.newUploadID(t, "x")
			url := e.orphanUpload(t, "x", id)
			key := tc.key(id)
			root := strings.TrimSuffix(key, "shard-3/chunk-in-flight.tar.zst")
			e.openMultipart(t, key)
			require.Equal(t, []string{key}, e.openMultipartKeys(t, strings.TrimSuffix(root, "/")))
			rootedMPUEndpoint2511(t, tc.deny)

			out, err := runOut(t, NewDeleteCmd(), url, "--region", testRegion, "--dry-run")
			t.Log(out)
			require.NoError(t, err, out)
			assert.Contains(t, out, "would abort 1 multipart upload(s)", "the dry run counts it")
			assert.Contains(t, out, "s3://"+e.bucket+"/"+key, "and names it")

			out, err = runOut(t, NewDeleteCmd(), url, "--region", testRegion, "--yes")
			t.Log(out)
			require.NoError(t, err, out)
			assert.Contains(t, out, "Deletion complete!")
			assert.Empty(t, e.openMultipartKeys(t, strings.TrimSuffix(root, "/")), "delete left the multipart upload "+
				"open, billed")
			assert.Empty(t, e.keys(t, "x/uploads/"+id))
			if tc.refused != "" {
				result := out[strings.Index(out, "Deletion complete!"):]
				assert.Contains(t, result, "Rooted roots:     the multipart uploads open under s3://"+e.bucket+"/"+
					tc.refused+id+"/ aren't listed, as S3 refused it")
			}
		})
	}
}

// denyRootedGets2553 answers each GET or HEAD of a key for which deny
// reports true with AccessDenied, as S3 answers a role whose s3:GetObject
// doesn't cover the key.
func denyRootedGets2553(t *testing.T, bucket string, deny func(key string) bool) {
	t.Helper()
	proxyEndpoint(t, func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			return false
		}
		key, ok := strings.CutPrefix(r.URL.Path, "/"+bucket+"/")
		if !ok || key == "" || !deny(key) {
			return false
		}
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><Error><Code>AccessDenied</Code>` +
			`<Message>Access Denied</Message></Error>`))
		return true
	})
	cargoconfig.ClearGlobalCache() // the commands' config is cached with the endpoint
	t.Cleanup(cargoconfig.ClearGlobalCache)
}

// TestDelete_ARefusedReadUnderTheSlashRootNamesEveryGrantTheReadTakes pins
// I1 of the #2553 review. The manifest of an upload a sync before v0.44.0
// stored for s3://b//x/ is under /x//uploads/<id>/, and the rooted read looks
// under /x/uploads/ first: a refusal there stops it. delete's refusal named
// s3:GetObject on b//x//uploads/* alone, and said S3 refused its read
// "there", quoting the refusal under /x/uploads/, so a role given exactly
// that grant got the same refusal back. It names the root S3 refused, and
// both grants.
func TestDelete_ARefusedReadUnderTheSlashRootNamesEveryGrantTheReadTakes(t *testing.T) {
	for _, tc := range []struct {
		name    string
		deny    func(key string) bool
		refused string // how the refusal names the roots S3 refused
	}{
		{"both roots refused", func(k string) bool { return strings.HasPrefix(k, "/x/") },
			"S3 refused delete's reads of s3://%[1]s//x/uploads/%[2]s/ and s3://%[1]s//x//uploads/%[2]s/ ("},
		{"the grant on /x//uploads/ alone", func(k string) bool {
			return strings.HasPrefix(k, "/x/") && !strings.HasPrefix(k, "/x//uploads/")
		}, "S3 refused delete's read of s3://%[1]s//x/uploads/%[2]s/, which it reads first, so it didn't take the one there ("},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newVersionedUploadEmulator(t)
			src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 2553 a\n"})
			_, err := e.upload(t, src, "x", "--direct-upload=false")
			require.NoError(t, err)
			id := e.newUploadID(t, "x")
			e.rootSlashUpload2545(t, "x", id)
			before := e.bucketState(t, "x")
			denyRootedGets2553(t, e.bucket, tc.deny)

			out, err := runOut(t, NewDeleteCmd(), "s3://"+e.bucket+"/x/uploads/"+id, "--region", testRegion, "--yes")
			t.Log(out)
			require.Error(t, err, "the delete went on:\n%s", out)
			t.Log(err)
			msg := err.Error()
			assert.Contains(t, msg, "refusing to delete upload "+id+": its manifest is at s3://"+e.bucket+"//x//uploads/"+
				id+"/"+manifest.ManifestFileNameGZ+", where a sync before v0.44.0 stored one to s3://"+e.bucket+"//x/, and "+
				fmt.Sprintf(tc.refused, e.bucket, id))
			assert.Contains(t, msg, "Run delete with a role that may read there: s3:GetObject on arn:aws:s3:::"+e.bucket+
				"//x/uploads/* and arn:aws:s3:::"+e.bucket+"//x//uploads/*")
			assert.Equal(t, before, e.bucketState(t, "x"), "nothing was deleted")
		})
	}
}
