//go:build integration

package cmd

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestBudgetReconcile_CountsTheCopyOfAFileNamedLikeAManifest pins #2169 end
// to end. A direct run before #2052 under x//j stored the source's files
// under the prefix cleaned, at x/j/uploads/<id>/files/, among them
// src/vendor/uploads/v1/manifest.txt, whose key holds an upload root,
// …/files/src/vendor/uploads/v1/, below the upload's own. The resume with
// #2052 stores them again under x//j and sweeps that root (#2111), keeping
// and booking the copies there. An object named "manifest.…" in a root made
// it hold a manifest, so manifest.txt made its own root another upload's:
// the resume left its copy unbooked, and reconcile didn't count it, while S3
// bills it. Only a manifest object's name counts now, so both count it, and
// agree.
//
// A root that also holds a manifest, manifest.json.gz, was still another
// upload's to the resume, which left the copy and booked none of it. #2806:
// no name tells whose the objects there are, so reconcile no longer counts
// the upload without them, by that name, but holds it (manifest_only), its
// entry as the resume booked it, and names the root. #2821: nor does the
// resume, which keeps what it finds in that root, as before, and books it
// all on the upload's entry, the object named like a manifest too, which
// errs high where they are another upload's, never low.
func TestBudgetReconcile_CountsTheCopyOfAFileNamedLikeAManifest(t *testing.T) {
	const aBody, namedBody = "cargoship-test 2169 a\n", "cargoship-test 2169 vendored manifest\n"
	const named = "src/vendor/uploads/v1/manifest.txt"
	for i, tc := range []struct {
		name     string
		manifest bool // the root of manifest.txt's copy also holds a manifest
	}{
		{name: "a root that holds a file named manifest.txt"},
		{name: "a root that holds a manifest too", manifest: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			deletionStore(t)
			ctx := context.Background()
			src := writeSourceTree(t, map[string]string{"a.txt": aBody, named: namedBody})
			parent := fmt.Sprintf("reconcile-named-2169-%d-%d", i, time.Now().UnixNano())
			prefix := parent + "//j"
			id := fmt.Sprintf("20261215-%016x", time.Now().UnixNano())
			e.saveInterruptedState2160(t, src, prefix, id)
			root := parent + "/j/uploads/" + id + "/files/"
			require.Equal(t, root, manifest.CleanedFilesRoot(prefix, id))
			// What the stopped run stored there, dated before the resume, as
			// the sweep takes what a stopped run left.
			e.putObject(t, root+"a.txt", aBody)
			e.putObject(t, root+named, namedBody)
			held := root + "src/vendor/uploads/v1/" + manifest.ManifestFileNameGZ
			const heldBody = "cargoship-test 2169 another upload's manifest\n"
			if tc.manifest {
				e.putObject(t, held, heldBody)
			}
			sweepEndpoint(t, "2026-01-01T00:00:00.000Z", false, false)

			out, err := resumeOut(t, id)
			require.NoError(t, err, out)
			t.Log(out)
			t.Setenv("AWS_ENDPOINT_URL", substrateURL)
			cargoconfig.ClearGlobalCache()
			for _, key := range []string{root + "a.txt", root + named} {
				_, err := e.s3.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(key)})
				require.NoError(t, err, "the resume keeps %s", key)
			}
			std := func() int64 {
				t.Helper()
				open := openEntriesOf(t, id)
				require.Len(t, open, 1)
				en := open[cargoconfig.StorageClassStandard]
				return en.PricedBytes()
			}
			files := int64(len(aBody) + len(namedBody))
			want := 2 * files // the files under x//j, and their copies the resume kept
			if tc.manifest {
				_, err := e.s3.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(held)})
				require.NoError(t, err, "the resume keeps the object named like a manifest")
				want += int64(len(heldBody)) // #2821: kept and booked, as the copy in its root is
				assert.Contains(t, out, "Kept 2 files (", "the resume names what it keeps in that root")
				assert.Contains(t, out, `in an upload root that holds an object named like a manifest, s3://`+e.bucket+"/"+
					root+"src/vendor/uploads/v1/", "and the root")
			}
			booked := std()
			require.Equal(t, want, booked, "the resume booked the files and the copies it kept")

			out, err = reconcileCLI(t, "p", "--apply")
			require.NoError(t, err, out)
			t.Log(out)
			assert.NotContains(t, out, "objects deleted", "nothing the resume kept is booked as deleted")
			if tc.manifest {
				assert.Contains(t, out, `warning: the upload's root under the prefix cleaned holds "s3://`+e.bucket+"/"+held+
					`", which the manifest doesn't record, in the upload root "s3://`+e.bucket+"/"+root+
					`src/vendor/uploads/v1/", which holds an object named like a manifest`, "the hold names the root")
				assert.Regexp(t, `manifest_only\s+"`+id+`"`, out, "the upload is held as booked")
			} else {
				assert.NotContains(t, out, "warning:")
				assert.Contains(t, out, "Unchanged: 1 entries agree with the listing")
			}
			assert.Equal(t, booked, std(), "the entry is left as the resume booked it")
		})
	}
}
