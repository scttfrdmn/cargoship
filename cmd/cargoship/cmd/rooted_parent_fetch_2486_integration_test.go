//go:build integration

package cmd

import (
	"context"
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

// TestBuildOn_AChainWhoseParentIsOnlyUnderTheRootedPrefixGetsAFullVersion
// pins #2486. A v0.44.0–v0.51.1 resume of a v0.43.1 child leaves the child's
// manifest at x/uploads/<id>/ and its parent's only under /x/uploads/<pid>/,
// where v0.43.1 stored it for s3://b//x. The chain readers of sync and
// `upload --incremental` looked for the parent at x/uploads/<pid>/ only, so
// sync refused to read the chain ("Fix the access or the damaged manifest, or
// rerun with --force") and upload refused with NoSuchKey and advised an
// upload without --incremental, which starts a new dataset. They read the
// parent where it is now, see a version held rooted, and store the full
// version #2141 decided, which continues the dataset.
func TestBuildOn_AChainWhoseParentIsOnlyUnderTheRootedPrefixGetsAFullVersion(t *testing.T) {
	for _, tc := range []struct {
		name string
		sync bool
		// headRooted: the child's objects are under /x/uploads/<id>/ too, and
		// its manifest records "/x", as the resume left it; at the current
		// location, recording "x", otherwise.
		headRooted bool
	}{
		{name: "sync, the child held rooted", sync: true, headRooted: true},
		{name: "sync, the child at the current location", sync: true},
		{name: "upload --incremental, the child held rooted", headRooted: true},
		{name: "upload --incremental, the child at the current location"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newVersionedUploadEmulator(t)
			ctx := context.Background()
			const prefix = "x"
			want := map[string]string{"old.txt": "cargoship-test 2486 old\n"}
			src := writeSourceTree(t, want)
			store := func(on string) (string, string) {
				t.Helper()
				known := uploadIDs(e.keys(t, prefix), prefix)
				var out string
				var err error
				if tc.sync {
					out, err = runOut(t, NewSyncCmd(), src, "s3://"+e.bucket+"/"+prefix, "--region", testRegion)
				} else {
					var args []string
					if on != "" {
						args = []string{"--incremental", "--prev-manifest", e.prevManifestFile(t, prefix, on)}
					}
					out, err = e.upload(t, src, prefix, args...)
				}
				require.NoError(t, err, out)
				return e.newUploadID(t, prefix, known...), out
			}
			parent, _ := store("")
			m1, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, parent)
			require.NoError(t, err)
			dataset, err := manifest.DatasetIDOf(ctx, m1, nil)
			require.NoError(t, err)
			want["mid.txt"] = "cargoship-test 2486 mid\n"
			touchFile(t, src, "mid.txt", want["mid.txt"], time.Now().Add(-2*time.Hour))
			child, _ := store(parent)
			m2, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, child)
			require.NoError(t, err)
			require.Equal(t, parent, m2.PreviousManifestID, "the test needs a child built on the parent")

			// The parent as v0.43.1 left it: manifest and data under /x/uploads/<pid>/.
			e.rootUpload(t, prefix, parent)
			e.rootObject(t, prefix+"/uploads/"+parent+"/"+manifest.ManifestFileNameGZ)
			require.Empty(t, e.keys(t, prefix+"/uploads/"+parent), "nothing of the parent is at the current location")
			if tc.headRooted {
				e.rootUpload(t, prefix, child)
			}
			want["new.txt"] = "cargoship-test 2486 new\n"
			touchFile(t, src, "new.txt", want["new.txt"], time.Now().Add(-time.Hour))

			full, out := store(child)
			t.Log(out)
			assert.NotContains(t, out, "NoSuchKey")
			assert.NotContains(t, out, "Fix the access or the damaged manifest")
			assert.Contains(t, out, "#2141", "it says why it stores a full version")
			assert.Contains(t, out, `records the prefix "/x"`)
			if !tc.headRooted {
				assert.Contains(t, out, "s3://"+e.bucket+"//x/uploads/"+parent+"/", "it names where the parent is")
			}
			m3, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, prefix, full)
			require.NoError(t, err)
			assert.Empty(t, m3.PreviousManifestID, "a full version builds on nothing")
			assert.Equal(t, manifest.SyncTypeFull, m3.SyncType)
			assert.Equal(t, dataset, m3.DatasetID, "it continues the dataset")
			assert.Equal(t, child, m3.ReplacesManifestID, "in place of a version built on the child")

			dest := t.TempDir()
			out, err = runOut(t, NewRestoreCmd(), "s3://"+e.bucket+"/"+prefix+"/uploads/"+full, dest, "--region",
				testRegion, "--all")
			require.NoError(t, err, "restore of the full version:\n%s", out)
			for name, body := range want {
				got, err := os.ReadFile(findRestored(t, dest, name))
				require.NoError(t, err, name)
				assert.Equal(t, body, string(got), name)
			}
		})
	}
}

// TestBuildOn_ARefusedReadOfTheRootedParentSaysWhereItMayBe pins the other
// half of #2486: a role whose policy covers only x/* is refused the read of
// the parent's manifest under /x/uploads/<pid>/, so the chain can't be read,
// and the build is refused as before. The refusal said only NoSuchKey; it
// names where the manifest may be, and S3's refusal there.
//
// #2529 review, M1: upload's refusal ended with an upload without
// --incremental, which starts a new dataset, and #2486 asked for none. Both
// refusals name the ways out: the read allowed, the version moved, or `sync
// --force`, which stores a full version that continues the dataset, as it
// does with the read still refused.
func TestBuildOn_ARefusedReadOfTheRootedParentSaysWhereItMayBe(t *testing.T) {
	for _, sync := range []bool{true, false} {
		name := "upload --incremental"
		if sync {
			name = "sync"
		}
		t.Run(name, func(t *testing.T) {
			e := newVersionedUploadEmulator(t)
			const prefix = "x"
			src := writeSourceTree(t, map[string]string{"old.txt": "cargoship-test 2486 old\n"})
			store := func(on string) (string, error) {
				t.Helper()
				if sync {
					return runOut(t, NewSyncCmd(), src, "s3://"+e.bucket+"/"+prefix, "--region", testRegion)
				}
				var args []string
				if on != "" {
					args = []string{"--incremental", "--prev-manifest", e.prevManifestFile(t, prefix, on)}
				}
				return e.upload(t, src, prefix, args...)
			}
			out, err := store("")
			require.NoError(t, err, out)
			parent := e.newUploadID(t, prefix)
			m1, err := manifest.DownloadFromS3(context.Background(), e.s3, e.bucket, prefix, parent)
			require.NoError(t, err)
			dataset, err := manifest.DatasetIDOf(context.Background(), m1, nil)
			require.NoError(t, err)
			touchFile(t, src, "mid.txt", "cargoship-test 2486 mid\n", time.Now().Add(-2*time.Hour))
			out, err = store(parent)
			require.NoError(t, err, out)
			child := e.newUploadID(t, prefix, parent)
			e.rootUpload(t, prefix, parent)
			e.rootObject(t, prefix+"/uploads/"+parent+"/"+manifest.ManifestFileNameGZ)
			touchFile(t, src, "new.txt", "cargoship-test 2486 new\n", time.Now().Add(-time.Hour))
			var next string
			if !sync {
				next = e.prevManifestFile(t, prefix, child) // read before the role is narrowed
			}
			before := e.bucketState(t, prefix)
			proxyEndpoint(t, func(w http.ResponseWriter, r *http.Request) bool {
				path := r.URL.EscapedPath()
				if !strings.Contains(path, "//x/") && !strings.Contains(path, "/%2Fx/") &&
					!strings.HasPrefix(r.URL.Query().Get("prefix"), "/") {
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

			if sync {
				out, err = store(child)
			} else {
				out, err = e.upload(t, src, prefix, "--incremental", "--prev-manifest", next)
			}
			t.Log(out)
			require.Error(t, err, out)
			t.Log(err)
			msg := err.Error()
			// #2545: and /x//uploads/<id>/, where a sync before v0.44.0 to
			// s3://b//x/ stored one.
			assert.Contains(t, msg, "S3 refused the reads of s3://"+e.bucket+"//x/uploads/"+parent+"/ and s3://"+e.bucket+
				"//x//uploads/"+parent+"/, where it may be, as a release before v0.44.0 stored an upload to s3://"+e.bucket+
				"//x at the first, and a sync before v0.44.0 stored one to s3://"+e.bucket+"//x/ at the second",
				"it names where the parent may be")
			assert.Equal(t, before, e.bucketState(t, prefix), "nothing was written")
			mv := func(from string) string {
				return "`aws s3 mv --recursive s3://" + e.bucket + "/" + from + parent + "/ s3://" + e.bucket + "/x/uploads/" +
					parent + "/`"
			}
			assert.Contains(t, msg, "To read it, allow s3:GetObject on arn:aws:s3:::"+e.bucket+"//x/uploads/* and "+
				"arn:aws:s3:::"+e.bucket+"//x//uploads/* and retry; or, with a role that may, move that version to s3://"+
				e.bucket+"/x/uploads/"+parent+"/ from whichever of the two holds it, as "+mv("/x/uploads/")+" or "+
				mv("/x//uploads/")+" moves it, and retry; or, to back up this source now, ")
			if sync {
				assert.Contains(t, msg, "rerun with --force to upload every file as a full version of the dataset")
				assert.NotContains(t, msg, "as a new full version", "that reads as a new dataset")
			} else {
				assert.Contains(t, msg, "run `cargoship sync --force` of it to the same destination, which stores every "+
					"file as a full version of the dataset")
				assert.NotContains(t, msg, "or upload without --incremental to store every file", "that starts a new dataset")
			}

			// The way that needs no one else: a full version that continues
			// the dataset, with the read still refused.
			known := uploadIDs(e.keys(t, prefix), prefix)
			out, err = runOut(t, NewSyncCmd(), src, "s3://"+e.bucket+"/"+prefix, "--region", testRegion, "--force")
			t.Log(out)
			require.NoError(t, err, "sync --force:\n%s", out)
			full := e.newUploadID(t, prefix, known...)
			m, err := manifest.DownloadFromS3(context.Background(), e.s3, e.bucket, prefix, full)
			require.NoError(t, err)
			assert.Empty(t, m.PreviousManifestID, "a full version builds on nothing")
			assert.Equal(t, manifest.SyncTypeFull, m.SyncType)
			assert.Equal(t, dataset, m.DatasetID, "it continues the dataset")
		})
	}
}

// TestBuildOn_AManifestUnderTheRootedPrefixThatRecordsNoRootedPrefixIsRefused
// pins I1 of the #2529 review. A release before v0.44.0 stored under
// /x/uploads/<id>/ a manifest that records "/x", which the chain's judgment
// sees held rooted. It judges that by the prefix recorded, not by where the
// manifest was read, so the parent's manifest moved there unchanged, still
// recording "x", was built on: an incremental version, on an object outside
// the prefix the guard judges, with no word of it. It is refused.
func TestBuildOn_AManifestUnderTheRootedPrefixThatRecordsNoRootedPrefixIsRefused(t *testing.T) {
	for _, sync := range []bool{true, false} {
		name := "upload --incremental"
		if sync {
			name = "sync"
		}
		t.Run(name, func(t *testing.T) {
			e := newVersionedUploadEmulator(t)
			const prefix = "x"
			src := writeSourceTree(t, map[string]string{"old.txt": "cargoship-test 2529 old\n"})
			store := func(on string) (string, error) {
				t.Helper()
				if sync {
					return runOut(t, NewSyncCmd(), src, "s3://"+e.bucket+"/"+prefix, "--region", testRegion)
				}
				var args []string
				if on != "" {
					args = []string{"--incremental", "--prev-manifest", e.prevManifestFile(t, prefix, on)}
				}
				return e.upload(t, src, prefix, args...)
			}
			out, err := store("")
			require.NoError(t, err, out)
			parent := e.newUploadID(t, prefix)
			touchFile(t, src, "mid.txt", "cargoship-test 2529 mid\n", time.Now().Add(-2*time.Hour))
			out, err = store(parent)
			require.NoError(t, err, out)
			child := e.newUploadID(t, prefix, parent)
			key := prefix + "/uploads/" + parent + "/" + manifest.ManifestFileNameGZ
			e.rootObject(t, key) // the manifest only, unchanged: it records "x"
			touchFile(t, src, "new.txt", "cargoship-test 2529 new\n", time.Now().Add(-time.Hour))
			before := e.bucketState(t, prefix)

			out, err = store(child)
			t.Log(out)
			require.Error(t, err, "it built on the manifest moved there:\n%s", out)
			t.Log(err)
			assert.Contains(t, err.Error(), "the manifest of upload "+parent+" at s3://"+e.bucket+"//"+key+" records the "+
				"prefix \"x\", which no release stored there")
			assert.Equal(t, before, e.bucketState(t, prefix), "nothing was written")
		})
	}
}

// TestReaders_RefuseAManifestUnderTheRootedPrefixThatRecordsNoRootedPrefix
// pins I1 of the #2529 review for the commands that read an upload by its
// URL, and its chain, under /x/uploads/<id>/ too: restore, verify and
// delete. A manifest there that records "x" was moved or written there by
// hand. Restore and verify read it, and delete deleted what it named; each
// refuses it now, and nothing is deleted.
func TestReaders_RefuseAManifestUnderTheRootedPrefixThatRecordsNoRootedPrefix(t *testing.T) {
	e := newVersionedUploadEmulator(t)
	const prefix = "x"
	src := writeSourceTree(t, map[string]string{"old.txt": "cargoship-test 2529 old\n"})
	out, err := runOut(t, NewSyncCmd(), src, "s3://"+e.bucket+"/"+prefix, "--region", testRegion)
	require.NoError(t, err, out)
	parent := e.newUploadID(t, prefix)
	touchFile(t, src, "mid.txt", "cargoship-test 2529 mid\n", time.Now().Add(-time.Hour))
	out, err = runOut(t, NewSyncCmd(), src, "s3://"+e.bucket+"/"+prefix, "--region", testRegion)
	require.NoError(t, err, out)
	child := e.newUploadID(t, prefix, parent)
	key := prefix + "/uploads/" + parent + "/" + manifest.ManifestFileNameGZ
	e.rootObject(t, key)
	refused := "the manifest of upload " + parent + " at s3://" + e.bucket + "//" + key + " records the prefix \"x\", " +
		"which no release stored there"
	before := e.bucketState(t, prefix)
	url := func(id string) string { return "s3://" + e.bucket + "/" + prefix + "/uploads/" + id }

	for _, r := range []struct {
		name string
		run  func() (string, error)
	}{
		{"restore", func() (string, error) {
			return runOut(t, NewRestoreCmd(), url(parent), t.TempDir(), "--region", testRegion, "--all")
		}},
		{"restore of a version built on it", func() (string, error) {
			return runOut(t, NewRestoreCmd(), url(child), t.TempDir(), "--region", testRegion, "--all")
		}},
		{"verify", func() (string, error) { return runOut(t, NewVerifyCmd(), url(parent), "--region", testRegion) }},
		{"verify of a version built on it", func() (string, error) {
			return runOut(t, NewVerifyCmd(), url(child), "--region", testRegion)
		}},
		{"delete", func() (string, error) {
			return runOut(t, NewDeleteCmd(), url(parent), "--region", testRegion, "--yes", "--allow-dependents",
				"--allow-dropping-files")
		}},
	} {
		t.Run(r.name, func(t *testing.T) {
			out, err := r.run()
			t.Log(out)
			require.Error(t, err, "it read the manifest moved there:\n%s", out)
			t.Log(err)
			assert.Contains(t, err.Error(), refused)
			assert.Equal(t, before, e.bucketState(t, prefix), "nothing was deleted")
		})
	}
}
