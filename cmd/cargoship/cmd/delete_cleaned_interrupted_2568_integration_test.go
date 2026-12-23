//go:build integration

package cmd

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"path"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
)

// TestDelete_DeletesTheFilesOfAnInterruptedUploadUnderThePrefixCleaned pins
// #2568. A direct upload to s3://b/x//y that a release from v0.31.0 to
// v0.51.1 made stored and recorded each file under the prefix as path.Join
// cleaned it, under x/y/uploads/<id>/ (in its files/ from v0.44.0), beside
// its manifest at x//y/uploads/<id>/ (#2052). A delete of such an upload
// that was interrupted took from its partial manifest only the keys under
// its own roots there (#1534), so it left the files stored and billed, said
// "Not looked at" of them (#2567), and printed "Deletion complete!". It
// deletes them as it deletes a final manifest's there, under #2088 review
// H1's binding: not when an upload's manifest is stored in a root they are
// in. So it deletes the copies of its files a resume kept there (#2126), as
// it does a final manifest's, and the files its run stored there after it
// last saved its partial manifest, which it never names, by the rule a
// resume's sweep deletes them by (#2111), and it aborts a multipart upload
// a stopped run left open there under the same rule (the #2572 review, I1),
// but for one in an upload root below the upload's own there, which it keeps,
// as the object beside it (the #2574 review, N-a). The plan names each, and
// says why it keeps one (N4). For one held rooted,
// the files under /x/y/uploads/<id>/ (#2143) go too, and one missing there
// is counted gone (#2567 review, round 3).
func TestDelete_DeletesTheFilesOfAnInterruptedUploadUnderThePrefixCleaned(t *testing.T) {
	for _, tc := range []struct {
		name string
		// layout lays upload id, which this build stored under x//y, out as
		// the case has it, and returns the keys of its files there.
		layout func(t *testing.T, e *uploadEmulator, id string) []string
		// gone deletes the first file; leftover stores a file the partial
		// manifest doesn't name in their files/ root, nested in an upload
		// root below the upload's own there; held stores a manifest in the
		// root they are in.
		gone, leftover, nested, held bool
		// copies is whether the files are the copies a resume kept.
		copies bool
		// mpu leaves in their files/ root a multipart upload a stopped run
		// left open; below, in an upload root below the upload's own there,
		// which holds a manifest unless bare.
		mpu, below, bare bool
	}{
		{name: "its files", layout: beforeTheFix2568},
		{name: "one already gone", layout: beforeTheFix2568, gone: true},
		{name: "a file its partial manifest doesn't name", layout: beforeTheFix2568, leftover: true},
		{name: "one in an upload root below its own", layout: beforeTheFix2568, leftover: true, nested: true},
		{name: "a manifest in their root", layout: beforeTheFix2568, leftover: true, held: true},
		{name: "the copies a resume kept", layout: resumedCopies2568, copies: true},
		{name: "held rooted, one already gone", gone: true,
			layout: func(t *testing.T, e *uploadEmulator, id string) []string { return e.rootedCleaned2143(t, id, true) }},
		{name: "a multipart upload a stopped run left there", layout: beforeTheFix2568, mpu: true},
		{name: "a multipart upload in their root, which holds a manifest", layout: beforeTheFix2568, held: true, mpu: true},
		{name: "a multipart upload in an upload root below their own, which holds a manifest", layout: beforeTheFix2568,
			mpu: true, below: true},
		{name: "a multipart upload in an upload root below their own", layout: beforeTheFix2568, leftover: true,
			nested: true, mpu: true, below: true, bare: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newVersionedUploadEmulator(t)
			id := e.uploadedIDWith(t, writeSourceTree(t, files2143), "x//y", "--force-direct-upload")
			files := tc.layout(t, e, id)
			require.Len(t, files, 2)
			root := files[0][:strings.Index(files[0], "/uploads/"+id+"/")+len("/uploads/"+id+"/")]
			e.interruptUpload(t, "x//y", id)
			url := "s3://" + e.bucket + "/x//y/uploads/" + id
			var open, below string
			if tc.mpu {
				open = root + "files/big.bin"
				if tc.below {
					// #2125 review B1′: an upload stored at a prefix inside
					// the files/ folder.
					if !tc.bare {
						below = root + "files/wp/uploads/2024/" + manifest.ManifestFileName
						e.putObject(t, below, "cargoship-test 2568 another upload's manifest")
					}
					open = root + "files/wp/uploads/2024/big.bin"
				}
				e.openMultipart(t, open)
				staleMultipart(t, false)
			} else {
				staleListing(t, nil)
			}
			deleted := files
			if tc.gone {
				e.deleteKeys(t, files[0])
				deleted = files[1:]
			}
			var late, left []string
			if tc.held {
				// manifest.json: the emulator before v0.136.0 held
				// manifest.json.gz's body for the partial manifest's root too
				// (#2142).
				left = append(left, root+manifest.ManifestFileName)
				e.putObject(t, left[0], "cargoship-test 2568 another upload's manifest")
			}
			if tc.leftover {
				late = []string{root + "files/late.txt"}
				if tc.nested {
					late = []string{root + "files/wp/uploads/2024/late.txt"} // #2125 review B1′: may be another upload's
				}
				e.putObject(t, late[0], "cargoship-test 2568 stored after the last save")
			}

			for _, args := range [][]string{{"--dry-run"}, {"--yes"}} {
				out, err := runOut(t, NewDeleteCmd(), append([]string{url, "--region", testRegion}, args...)...)
				require.NoError(t, err, "%v:\n%s", args, out)
				assert.NotContains(t, out, "Not looked at", "%v: its files are under a root the delete lists", args)
				// #2782 review, round 3: what it keeps in the root is named
				// as left there, on this path too. Round 5, 2: but for what
				// a Kept line names, each file of an upload root that holds a
				// manifest, or of one below the upload's own: the manifest
				// the root holds, which nothing else names.
				keptThere := 0
				if tc.held {
					keptThere = 1
				}
				if keptThere == 0 {
					assert.NotContains(t, out, "Not deleted", "%v", args)
				} else {
					assert.Contains(t, out, "\n   Not deleted:      "+strconv.Itoa(keptThere)+" object(s) under s3://"+e.bucket+"/"+root+",",
						"%v", args)
				}
				if tc.gone {
					assert.Contains(t, out, "\n   Already gone:     1 data object(s) the manifest names are not in S3\n", "%v", args)
				} else {
					assert.NotContains(t, out, "Already gone", "%v", args)
				}
				named := append(append([]string(nil), deleted...), late...)
				switch {
				case tc.held:
					assert.Contains(t, out, "\n   Kept:             "+strconv.Itoa(len(named))+" object(s) under s3://"+e.bucket+"/"+
						root+"; not deleted, since an upload's manifest is stored in an upload root each is in, so it may "+
						"be that upload's\n", "%v", args)
					named = nil
				case tc.nested:
					assert.Contains(t, out, "\n   Kept:             1 object(s) under s3://"+e.bucket+"/"+root+", each in an "+
						"upload root below this upload's there, so it may be another upload's: one stored at a prefix inside "+
						"the files/ folder", "%v", args)
					named = deleted
				}
				assert.NotContains(t, out, "such as a copy at the bucket root", "%v: the #2572 review, N4", args)
				switch {
				case tc.held:
				case tc.copies:
					assert.Contains(t, out, "\n   Copies:           2 copies of the files where a direct upload before "+
						"v0.52.0 stored them", "%v", args)
				default:
					files := map[int]string{1: "1 file", 2: "2 files"}[len(deleted)] +
						" of this upload where a direct upload before v0.52.0 stored " + map[int]string{1: "it", 2: "them"}[len(deleted)]
					assert.Contains(t, out, "\n   Collapsed prefix: "+files+", under the prefix with its // or . or .. "+
						"collapsed; to be deleted with it\n", "%v", args)
				}
				if tc.leftover && !tc.held && !tc.nested {
					assert.Contains(t, out, "\n   Not in manifest:  1 object(s) under s3://"+e.bucket+"/"+root+"files/ the "+
						"partial manifest doesn't name, where a direct upload of a release from v0.44.0 to v0.51.1 stored "+
						"this upload's files: files its run stored there after it last saved the partial manifest; deleted "+
						"with it, by the rule a resume deletes them by\n", "%v", args)
				}
				for _, k := range append(append([]string(nil), deleted...), late...) {
					assert.Contains(t, out, "\n     - s3://"+e.bucket+"/"+k+"\n", "%v: the plan names %s", args, k)
				}
				switch {
				case tc.mpu && tc.held:
					// Nothing of the upload's is taken from another's root,
					// nor is its multipart upload looked at.
					assert.NotContains(t, out, "Incomplete:", "%v", args)
					assert.NotContains(t, out, "Not aborted:", "%v", args)
				case tc.below:
					assert.Contains(t, out, "\n   Not aborted:      1 multipart upload(s) under s3://"+e.bucket+"/"+root+
						" that may be another upload's: one in an upload root below this upload's there, or in one that "+
						"holds an upload's manifest, or at a key outside its files/ or with a \".\", \"..\" or empty segment "+
						"there; S3 bills their parts until they are aborted\n     - s3://"+e.bucket+"/"+open+"\n", "%v", args)
					assert.Contains(t, out, "\n   Kept:             1 object(s) under s3://"+e.bucket+"/"+root+", each in an "+
						"upload root below this upload's there", "%v", args)
					assert.NotContains(t, out, "Incomplete:", "%v", args)
				case tc.mpu:
					assert.Contains(t, out, "\n   Incomplete:       1 multipart upload(s) under s3://"+e.bucket+"/"+root+
						" that received no part for over 15m0s; aborted with it (S3 bills their parts until they are)\n",
						"%v", args)
				}
				if args[0] == "--yes" {
					assert.Contains(t, out, "\n✅ Deletion complete!\n")
					if tc.mpu && !tc.held && !tc.below {
						assert.Contains(t, out, "\n   Aborted:          1 multipart upload(s), and their parts\n")
					}
				}
			}

			switch {
			case tc.held:
				left = append(append(left, deleted...), late...)
			case tc.nested:
				left = late
			case tc.below:
				left = []string{below}
			}
			assert.ElementsMatch(t, left, e.state2143(t), "what is left of the upload")
			if tc.mpu && (tc.held || tc.below) {
				assert.Equal(t, []string{open}, e.openMultipartKeys(t, "x/y"), "another upload's may be kept open")
			} else {
				assert.Empty(t, e.openMultipartKeys(t, "x/y"), "one a stopped run left is aborted")
			}
		})
	}
}

// TestDelete_RefusesAnInterruptedUploadWhoseRunMayStillStoreItsFilesThere
// pins the #2572 review, I1. A direct run of a release before v0.52.0 to
// s3://b/x//y stores only its partial manifests under x//y/uploads/<id>/;
// its files go under x/y/uploads/<id>/, or, for one held rooted, under
// /x/y/uploads/<id>/ (#2143). The "may still be running" check (#1534,
// #1621) dated only what is under the upload's own roots, so a delete of
// such a run whose partial-manifest saves keep failing (#1160), or that is
// storing a large file by multipart upload, deleted the files under it:
// the files the partial manifest names there, and the files it stored
// since, as ones it stored after its last save. The final manifest it then
// writes names files that are gone. A file or a multipart upload there that
// is new refuses the delete, as one under its own roots does, and so does
// one there the re-check just before the delete finds.
func TestDelete_RefusesAnInterruptedUploadWhoseRunMayStillStoreItsFilesThere(t *testing.T) {
	for _, tc := range []struct {
		name   string
		rooted bool // held rooted (#2143)
		mpu    bool // a multipart upload receiving parts there, and every object dated old
		// meanwhile is whether it is stored there while the delete waits
		// for confirmation.
		meanwhile bool
	}{
		{name: "a file stored there just now"},
		{name: "held rooted, its files stored there just now", rooted: true},
		{name: "a multipart upload there receiving parts", mpu: true},
		{name: "a file stored there while it waited", meanwhile: true},
		{name: "a multipart upload there started while it waited", mpu: true, meanwhile: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newVersionedUploadEmulator(t)
			id := e.uploadedIDWith(t, writeSourceTree(t, files2143), "x//y", "--force-direct-upload")
			root := "x/y/uploads/" + id + "/"
			if tc.rooted {
				e.rootedCleaned2143(t, id, true)
				root = "/" + root
			} else {
				beforeTheFix2568(t, e, id)
			}
			e.interruptUpload(t, "x//y", id)
			want := "refusing to delete " + id + ": it has no final manifest, and an object under s3://" + e.bucket + "/" +
				root + ", where a run of a release before v0.52.0 stores its objects, was written "
			if tc.mpu {
				want = "refusing to delete " + id + ": a multipart upload at s3://" + e.bucket + "/" + root +
					"files/big.bin received a part "
			}
			runs := [][]string{{"--dry-run"}, {"--yes"}}
			var mu sync.Mutex
			guards, fresh := 0, false
			var startErr error
			switch {
			case tc.meanwhile:
				runs = runs[1:]
				freshUnder2568(t, func(prefix string) bool {
					mu.Lock()
					defer mu.Unlock()
					// The second listing of every manifest is the re-check
					// before deleting.
					if prefix == manifest.UploadsPrefix("x//y") {
						if guards++; guards == 2 && tc.mpu {
							startErr = e.startMultipart2568(root + "files/big.bin")
						}
						fresh = guards >= 2 && !tc.mpu
					}
					return fresh && strings.HasPrefix(prefix, "x/y/")
				})
			case tc.mpu:
				e.openMultipart(t, root+"files/big.bin")
				staleListing(t, nil)
			case tc.rooted:
				freshUnder2568(t, func(prefix string) bool { return strings.HasPrefix(prefix, "/x/y/") })
			default:
				e.putObject(t, root+"files/late.txt", "cargoship-test 2568 stored by a run still going")
				freshUnder2568(t, func(prefix string) bool { return strings.HasPrefix(prefix, "x/y/") })
			}
			before := e.state2143(t)
			require.NotEmpty(t, e.keys(t, strings.TrimSuffix(root, "/")))

			for _, args := range runs {
				out, err := runOut(t, NewDeleteCmd(), append([]string{"s3://" + e.bucket + "/x//y/uploads/" + id, "--region",
					testRegion}, args...)...)
				require.Error(t, err, "%v:\n%s", args, out)
				msg := err.Error()
				if tc.meanwhile {
					mu.Lock()
					require.GreaterOrEqual(t, guards, 2, "the delete never re-checked before deleting:\n%s", out)
					require.NoError(t, startErr)
					mu.Unlock()
					assert.Contains(t, msg, "(found re-checking just before the delete)")
				}
				if args[0] == "--dry-run" {
					msg = out
					assert.Contains(t, out, "⛔ This delete would be REFUSED: ", "%v", args)
				}
				assert.Contains(t, msg, want, "%v", args)
				assert.Contains(t, msg, "may still be running", "%v", args)
				if !tc.mpu {
					assert.Contains(t, msg, "retry once nothing under uploads/"+id+"/ or s3://", "%v", args)
					assert.Contains(t, msg, " or s3://"+e.bucket+"/"+root+" has been written for 5m0s", "%v", args)
				}
			}
			assert.ElementsMatch(t, before, e.state2143(t), "nothing is deleted")
			if tc.mpu {
				assert.Equal(t, []string{root + "files/big.bin"}, e.openMultipartKeys(t, "x/y"), "nor aborted")
			}
		})
	}
}

// startMultipart2568 is openMultipart, for a proxy's handler, where require
// can't stop the test.
func (e *uploadEmulator) startMultipart2568(key string) error {
	ctx := context.Background()
	mpu, err := e.s3.CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{Bucket: aws.String(e.bucket), Key: aws.String(key)})
	if err != nil {
		return err
	}
	_, err = e.s3.UploadPart(ctx, &s3.UploadPartInput{Bucket: aws.String(e.bucket), Key: aws.String(key), UploadId: mpu.UploadId,
		PartNumber: aws.Int32(1), Body: bytes.NewReader([]byte("cargoship-test 2568 part"))})
	return err
}

// TestDelete_KeepsAFileOfAnInterruptedUploadUnderThePrefixCleanedThatAnotherUploadNames
// pins the #2572 review, N2 and N1: a file in the upload's files/ root under
// the prefix cleaned that its partial manifest doesn't name, and another
// upload's manifest does, is that upload's data, and is kept, as one under
// its own uploads/<id>/ is (#1021, #1432). One an upload written while the
// delete waited for confirmation names is kept too: it was deleted, as the
// re-check just before the delete split only those under uploads/<id>/
// again, and the guard it ran on the keys it deletes doesn't count a name by
// the copy of a file (#2126). The plan and the summary name where it is, and
// the upload that names it; they said "under uploads/<id>/", and named no
// upload.
func TestDelete_KeepsAFileOfAnInterruptedUploadUnderThePrefixCleanedThatAnotherUploadNames(t *testing.T) {
	for _, tc := range []struct {
		name      string
		meanwhile bool // named by a manifest written while the delete waited
	}{
		{name: "named before the delete"},
		{name: "named while the delete waited", meanwhile: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			e := newVersionedUploadEmulator(t)
			id := e.uploadedIDWith(t, writeSourceTree(t, files2143), "x//y", "--force-direct-upload")
			beforeTheFix2568(t, e, id)
			root := "x/y/uploads/" + id + "/"
			late := root + "files/late.txt"
			const body = "cargoship-test 2568 stored after the last save, and named by another upload"
			e.putObject(t, late, body)
			other := e.uploadedIDWith(t, writeSourceTree(t, map[string]string{"o.txt": "cargoship-test 2568 o\n"}), "x//y",
				"--force-direct-upload")
			m, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, "x//y", other)
			require.NoError(t, err)
			// Another upload's manifest names a key under the prefix cleaned
			// as it is only when it is its own (#2088 review, H1). This one
			// names the file where a build with #2052 stores it, under
			// x//y/uploads/<id>/files/, whose reader reads the copy a resume
			// kept under the prefix cleaned (#2126) when it is missing
			// there: late.
			m.Files = append(m.Files, manifest.FileEntry{Path: "late.txt", Size: int64(len(body)),
				S3Key: manifest.UploadKey("x//y", id, "files/late.txt")})
			m.TotalFiles = int64(len(m.Files))
			e.interruptUpload(t, "x//y", id)
			others := e.keys(t, "x//y/uploads/"+other)
			require.NotEmpty(t, others)

			runs := [][]string{{"--dry-run"}, {"--yes"}}
			var mu sync.Mutex
			named, guards := !tc.meanwhile, 0
			var nameErr error
			if tc.meanwhile {
				runs = runs[1:]
				staleListing(t, func(prefix string) {
					mu.Lock()
					defer mu.Unlock()
					// The second listing of every manifest is the re-check
					// before deleting.
					if prefix == manifest.UploadsPrefix("x//y") {
						if guards++; guards == 2 {
							named, nameErr = true, m.UploadToS3(ctx, e.s3, true)
						}
					}
				})
			} else {
				require.NoError(t, m.UploadToS3(ctx, e.s3, true))
				staleListing(t, nil)
			}

			kept := "\n   Kept:             1 object(s) under s3://" + e.bucket + "/" + root + "files/ that other uploads name (" +
				other + "); not deleted, they are those uploads' data\n     - s3://" + e.bucket + "/" + late + "\n"
			for _, args := range runs {
				out, err := runOut(t, NewDeleteCmd(), append([]string{"s3://" + e.bucket + "/x//y/uploads/" + id, "--region",
					testRegion}, args...)...)
				mu.Lock()
				require.True(t, named, "the delete never re-checked before deleting:\n%s", out)
				require.NoError(t, nameErr)
				mu.Unlock()
				require.NoError(t, err, "%v:\n%s", args, out)
				plan, result, _ := strings.Cut(out, "Deleting ")
				if tc.meanwhile {
					assert.Contains(t, plan, "\n   Not in manifest:  1 object(s) under s3://"+e.bucket+"/"+root+"files/ ",
						"the plan was made before it was named")
					assert.Contains(t, result, kept)
				} else {
					assert.Contains(t, plan, kept, "%v", args)
					assert.NotContains(t, plan, "Not in manifest:  1 object(s) under s3://", "%v", args)
				}
			}
			assert.ElementsMatch(t, append(others, late), e.state2143(t), "the other upload's objects are left, and the file it names")
		})
	}
}

// TestDelete_LooksUnderThePrefixCleanedForAnInterruptedUploadWhosePartialManifestNamesNoFileThere
// pins the #2572 review, N3. The files/ root under the prefix cleaned was
// listed only when the partial manifest named a file there, and a partial
// manifest saved before the run finished a file names none: the delete took
// the partial manifest, the upload's only record, said it was complete, and
// left the files there, with no word of them. It takes them, as it takes
// those of one that names a file there. Where it can't tell whether there
// are any, as for a partial manifest it can't read (--allow-unreadable,
// #1714), or a root it can't list, it says so, and deletes nothing there.
func TestDelete_LooksUnderThePrefixCleanedForAnInterruptedUploadWhosePartialManifestNamesNoFileThere(t *testing.T) {
	for _, tc := range []struct {
		name       string
		unreadable bool // its partial manifest can't be read
		denied     bool // S3 denies listing x/y/
		why        string
	}{
		{name: "saved before a file was stored"},
		{name: "a partial manifest it can't read", unreadable: true, why: "the partial manifest that would say whether " +
			"this upload was one can't be read"},
		{name: "a root it can't list", denied: true, why: "it can't be listed ("},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			e := newVersionedUploadEmulator(t)
			id := e.uploadedIDWith(t, writeSourceTree(t, files2143), "x//y", "--force-direct-upload")
			files := beforeTheFix2568(t, e, id)
			root := "x/y/uploads/" + id + "/"
			m, err := manifest.DownloadFromS3(ctx, e.s3, e.bucket, "x//y", id)
			require.NoError(t, err)
			m.Files, m.TotalFiles, m.TotalBytes = nil, 0, 0
			require.NoError(t, m.UploadToS3(ctx, e.s3, true))
			e.interruptUpload(t, "x//y", id)
			args := []string{"s3://" + e.bucket + "/x//y/uploads/" + id, "--region", testRegion}
			if tc.unreadable {
				e.putObject(t, manifest.UploadKey("x//y", id, manifest.PartialManifestFileNameGZ), "cargoship-test 2568 not gzip")
				args = append(args, "--allow-unreadable")
			}
			staleListing(t, nil)
			if tc.denied {
				refuseListings2521(t, func(prefix string) bool { return strings.HasPrefix(prefix, "x/y/") })
			}

			for _, run := range [][]string{{"--dry-run"}, {"--yes"}} {
				out, err := runOut(t, NewDeleteCmd(), append(append([]string(nil), args...), run...)...)
				require.NoError(t, err, "%v:\n%s", run, out)
				if tc.why == "" {
					assert.Contains(t, out, "\n   Not in manifest:  2 object(s) under s3://"+e.bucket+"/"+root+"files/ the "+
						"partial manifest doesn't name, ", "%v", run)
					for _, k := range files {
						assert.Contains(t, out, "\n     - s3://"+e.bucket+"/"+k+"\n", "%v", run)
					}
					continue
				}
				line := "\n   Not looked at:    s3://" + e.bucket + "/" + root + ", where a direct upload of a release from " +
					"v0.31.0 to v0.51.1 to s3://" + e.bucket + "/x//y stored its files: " + tc.why
				assert.Contains(t, out, line, "%v", run)
				assert.Contains(t, out, "so what is there isn't deleted. If it holds this upload's files, remove them by "+
					"hand ("+pipeline.StrayPrefixRemovalGuide+")\n", "%v", run)
				if run[0] == "--yes" {
					_, result, _ := strings.Cut(out, "Deletion complete!")
					assert.Contains(t, result, line, "the summary says it too")
				}
			}
			if tc.why == "" {
				assert.Empty(t, e.state2143(t), "its files go with it")
			} else {
				assert.ElementsMatch(t, files, e.state2143(t), "nothing there is deleted")
			}
		})
	}
}

// TestDelete_NamesTheFilesARunStoppedBeforeItsFirstSaveLeftUnderThePrefixCleaned
// pins the #2572 review, (b): a direct run of a release before v0.52.0 to
// s3://b/x//y that stopped before it first saved its partial manifest left
// nothing under x//y/uploads/<id>/, and its files under x/y/uploads/<id>/.
// Delete said "nothing else is stored", and to check the upload ID and the
// prefix, which were right. It names where the files are, and deletes
// nothing: no manifest binds them to the upload.
func TestDelete_NamesTheFilesARunStoppedBeforeItsFirstSaveLeftUnderThePrefixCleaned(t *testing.T) {
	e := newVersionedUploadEmulator(t)
	id := e.uploadedIDWith(t, writeSourceTree(t, files2143), "x//y", "--force-direct-upload")
	files := beforeTheFix2568(t, e, id)
	e.deleteKeys(t, e.keys(t, "x//y")...)
	require.ElementsMatch(t, files, e.state2143(t))

	for _, args := range [][]string{{"--dry-run"}, {"--yes"}} {
		out, err := runOut(t, NewDeleteCmd(), append([]string{"s3://" + e.bucket + "/x//y/uploads/" + id, "--region",
			testRegion}, args...)...)
		require.Error(t, err, "%v:\n%s", args, out)
		assert.Contains(t, err.Error(), "no manifest is stored for upload "+id+" under s3://"+e.bucket+"/x//y, and nothing "+
			"else is stored under its uploads/"+id+"/, but objects are stored under s3://"+e.bucket+"/x/y/uploads/"+id+
			"/, where a direct upload of a release from v0.31.0 to v0.51.1 to s3://"+e.bucket+"/x//y stored its files", "%v", args)
		assert.Contains(t, err.Error(), pipeline.StrayPrefixRemovalGuide, "%v", args)
	}
	assert.ElementsMatch(t, files, e.state2143(t), "nothing is deleted")
}

// TestDelete_DeletesNothingOfAnInterruptedUploadWhoseCleanedRootCantBeListed
// pins #2568 where S3 denies listing the upload's root under the prefix
// cleaned, as it does a role whose s3:ListBucket has an s3:prefix condition
// on x//y. The delete can't tell which of the files the partial manifest
// names there are stored, nor which others its run left there, nor whether
// the run is still storing them, so it deletes nothing and names the root,
// as it does for a final manifest's files there. It deleted what was under
// x//y/uploads/<id>/, and the partial manifest last, and left them named by
// nothing.
func TestDelete_DeletesNothingOfAnInterruptedUploadWhoseCleanedRootCantBeListed(t *testing.T) {
	e := newVersionedUploadEmulator(t)
	id := e.uploadedIDWith(t, writeSourceTree(t, files2143), "x//y", "--force-direct-upload")
	beforeTheFix2568(t, e, id)
	e.interruptUpload(t, "x//y", id)
	staleListing(t, nil)
	root := "x/y/uploads/" + id + "/"
	refuseListings2521(t, func(prefix string) bool { return strings.HasPrefix(prefix, "x/y/") })
	before := e.state2143(t)

	for _, args := range [][]string{{"--dry-run"}, {"--yes"}} {
		out, err := runOut(t, NewDeleteCmd(), append([]string{"s3://" + e.bucket + "/x//y/uploads/" + id, "--region", testRegion},
			args...)...)
		require.Error(t, err, "%v:\n%s", args, out)
		assert.Contains(t, err.Error(), "unable to list the objects of upload "+id+", so nothing was deleted: list s3://"+
			e.bucket+"/"+root+": ", "%v", args)
		assert.Contains(t, err.Error(), "AccessDenied", "%v", args)
	}
	assert.ElementsMatch(t, before, e.state2143(t), "nothing is deleted")
}

// TestDelete_KeepsOpenAMultipartUploadUnderTheRootedCleanedRootThatMayBeAnotherUploads
// pins the #2574 review, F1. A delete of an upload held rooted, whose
// manifest records "/x//y", lists the multipart uploads under
// /x/y/uploads/<id>/ (#2484), where a release before v0.44.0, and a
// v0.44.0–v0.51.1 resume of a state one saved, stored its files (#2143). It
// aborted each stale one there, though that root is in the uploads/ tree of
// /x/y, and the plan said "Not deleted … may be another's" of the manifest
// of an upload stored inside its files/ and "Incomplete: … aborted with it"
// of that upload's multipart upload. It aborts one there only by the rule
// it aborts one under x/y/uploads/<id>/ by, and names the others: one in an
// upload root that holds a manifest, one in an upload root below the
// upload's own (N-a), and one outside its files/. The #2574 review, N-b: for
// one a release before v0.44.0 stored, with its files directly under that
// root, not in a files/, its own was named so too, "at a key outside its
// files/"; it is judged by the same rule, with the root as its files'.
func TestDelete_KeepsOpenAMultipartUploadUnderTheRootedCleanedRootThatMayBeAnotherUploads(t *testing.T) {
	for _, tc := range []struct {
		name string
		// at is the key of the multipart upload under the upload's root
		// there; held stores a manifest in its upload root; aborted is
		// whether the delete aborts it; before044 lays the upload out as
		// v0.43.1 stored it, which is complete.
		at                       string
		held, aborted, before044 bool
	}{
		{name: "in another upload's root", at: "files/sub/uploads/20240101-b/big.bin", held: true},
		{name: "in an upload root below its own", at: "files/sub/uploads/20240101-b/big.bin"},
		{name: "outside its files/", at: "big.bin"},
		{name: "in its files/", at: "files/big.bin", aborted: true},
		{name: "v0.43.1, beside its files", at: "d/big.bin", aborted: true, before044: true},
		{name: "v0.43.1, in another upload's root", at: "sub/uploads/20240101-b/big.bin", held: true, before044: true},
		{name: "v0.43.1, in an upload root below its own", at: "sub/uploads/20240101-b/big.bin", before044: true},
	} {
		for _, interrupted := range []bool{false, true} {
			if interrupted && tc.before044 {
				continue
			}
			t.Run(tc.name+map[bool]string{false: "", true: ", interrupted"}[interrupted], func(t *testing.T) {
				e := newVersionedUploadEmulator(t)
				id := e.uploadedIDWith(t, writeSourceTree(t, files2143), "x//y", "--force-direct-upload")
				e.rootedCleaned2143(t, id, !tc.before044)
				if interrupted {
					e.interruptUpload(t, "x//y", id)
				}
				root := "/x/y/uploads/" + id + "/"
				open := root + tc.at
				var left []string
				if tc.held {
					left = []string{path.Dir(open) + "/" + manifest.ManifestFileName}
					e.putObject(t, left[0], "cargoship-test 2574 another upload's manifest")
				}
				e.openMultipart(t, open)
				staleMultipart(t, false)

				for _, args := range [][]string{{"--dry-run"}, {"--yes"}} {
					out, err := runOut(t, NewDeleteCmd(), append([]string{"s3://" + e.bucket + "/x//y/uploads/" + id, "--region",
						testRegion}, args...)...)
					require.NoError(t, err, "%v:\n%s", args, out)
					if tc.aborted {
						assert.Contains(t, out, "\n   Incomplete:       1 multipart upload(s) under s3://"+e.bucket+"/"+root+
							" that received no part for over 15m0s; aborted with it", "%v", args)
						assert.NotContains(t, out, "Not aborted:", "%v", args)
						if args[0] == "--yes" {
							assert.Contains(t, out, "\n   Aborted:          1 multipart upload(s), and their parts\n")
						}
						continue
					}
					assert.Contains(t, out, "\n   Not aborted:      1 multipart upload(s) under s3://"+e.bucket+"/"+root+
						" that may be another upload's: one in an upload root below this upload's there, or in one that "+
						"holds an upload's manifest, or at a key outside its files/ or with a \".\", \"..\" or empty segment "+
						"there; S3 bills their parts until they are aborted\n     - s3://"+e.bucket+"/"+open+"\n", "%v", args)
					assert.NotContains(t, out, "Incomplete:", "%v", args)
					assert.NotContains(t, out, "Aborted:", "%v", args)
					if tc.held {
						assert.Contains(t, out, "\n   Not deleted:      1 object(s) under s3://"+e.bucket+"/"+root+" the "+
							"manifest doesn't name.", "%v", args)
					}
				}

				assert.ElementsMatch(t, left, e.state2143(t), "what is left")
				if tc.aborted {
					assert.Empty(t, e.openMultipartKeys(t, "/x/y"), "one a stopped run left is aborted")
				} else {
					assert.Equal(t, []string{open}, e.openMultipartKeys(t, "/x/y"), "one that may be another upload's is left open")
				}
			})
		}
	}
}

// beforeTheFix2568 lays upload id under x//y out as a direct upload before
// v0.52.0 stored it (asBeforeTheFix2052), and returns its files' keys there.
func beforeTheFix2568(t *testing.T, e *uploadEmulator, id string) []string {
	t.Helper()
	e.asBeforeTheFix2052(t, "x//y", id)
	files := e.keys(t, "x/y")
	for _, k := range files {
		require.True(t, strings.HasPrefix(k, "x/y/uploads/"+id+"/files/"), k)
	}
	return files
}

// resumedCopies2568 stores, at x/y/uploads/<id>/files/, a copy of each file
// of upload id under x//y with its body, as a resume with #2052 of a direct
// run before it that stopped before its first partial-manifest save kept
// them (#2125), and returns their keys.
func resumedCopies2568(t *testing.T, e *uploadEmulator, id string) []string {
	t.Helper()
	var copies []string
	for _, k := range e.keys(t, "x//y/uploads/"+id+"/files") {
		c := "x/y/" + strings.TrimPrefix(k, "x//y/")
		e.put2141(t, c, e.objectBody(t, k))
		copies = append(copies, c)
	}
	return copies
}

// freshUnder2568 points the CLI at a proxy in front of the emulator whose
// listings date every object 2026-01-01, as staleListing's do, but for those
// fresh picks by their prefix, which keep S3's dates: the objects there are
// a run's that is still storing them.
func freshUnder2568(t *testing.T, fresh func(prefix string) bool) {
	t.Helper()
	target, err := url.Parse(substrateURL)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(target)
	proxy.ModifyResponse = func(resp *http.Response) error {
		q := resp.Request.URL.Query()
		if !q.Has("list-type") || fresh(q.Get("prefix")) {
			return nil
		}
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			return err
		}
		_ = resp.Body.Close()
		body = lastModifiedRE.ReplaceAll(body, []byte("<LastModified>2026-01-01T00:00:00.000Z</LastModified>"))
		resp.Body = io.NopCloser(bytes.NewReader(body))
		resp.ContentLength = int64(len(body))
		resp.Header.Set("Content-Length", strconv.Itoa(len(body)))
		return nil
	}
	srv := httptest.NewServer(proxy)
	t.Cleanup(srv.Close)
	t.Setenv("AWS_ENDPOINT_URL", srv.URL)
}
