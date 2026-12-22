//go:build integration

package cmd

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestResume_SweepsWhatAStoppedRunLeftUnderThePrefixCleaned pins #2111
// item 1 through `cargoship resume`. A direct run before #2052 under x//j
// stored its files under the prefix path.Join cleaned, x/j/uploads/<id>/files/,
// and one stopped before its first partial-manifest save recorded none of
// them. The resume stores each file the source has again under the prefix as
// typed, and its sweep listed only x//j/uploads/<id>/, so the stopped run's
// copy of a file the source no longer has stayed, named by no manifest, and
// billed. The sweep lists the files/ root under the prefix cleaned too now,
// and deletes such a copy, unless a manifest is stored in its root, as
// `cargoship delete` leaves one then (#2088 review H1). The copy of a file
// the resume stored again is kept, and said: a store can list x//j/… and
// x/j/… apart but hold one body for the two, as Substrate did before v0.136.0
// (#2142), where deleting the copy deleted the resume's file, which the
// restore found gone. S3, and the emulator now, keep the two apart, so the
// copy is a second object, billed: the resume says it can be deleted, and
// counts it (#2724).
//
// #2381: a manifest of this upload's ID in that root is its manifest under
// the prefix as path.Join cleans it, another spelling of the prefix, so the
// resume is refused before it stores or deletes anything. H1's keep of a file
// in a root that holds a manifest is reached now only when S3 denies the
// listing of that spelling (refuseOtherSpelling).
func TestResume_SweepsWhatAStoppedRunLeftUnderThePrefixCleaned(t *testing.T) {
	for i, tc := range []struct {
		name     string
		manifest bool // an upload's manifest is stored in the root the copy is in
	}{
		{name: "no manifest in its root"},
		{name: "a manifest in its root", manifest: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			ctx := context.Background()
			src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 2111 a\n", "b.txt": "cargoship-test 2111 b\n",
				"c.txt": "cargoship-test 2111 c\n"})
			data, err := os.ReadFile(filepath.Join(src, "a.txt"))
			require.NoError(t, err)
			parent := fmt.Sprintf("resume-sweep-cleaned-2111-%d-%d", i, time.Now().UnixNano())
			prefix := parent + "//j"
			id := fmt.Sprintf("20261209-%016x", time.Now().UnixNano())
			e.saveInterruptedState(t, src, prefix, id, resume.TransferModeDirect)
			put := func(key string, body []byte) {
				t.Helper()
				_, err := e.s3.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(key),
					Body: bytes.NewReader(body)})
				require.NoError(t, err)
			}
			// As the run before #2052 keyed them: a file the source has, and
			// one it no longer has.
			copied := parent + "/j/uploads/" + id + "/files/a.txt"
			put(copied, data)
			leftover := parent + "/j/uploads/" + id + "/files/gone.txt"
			put(leftover, []byte("cargoship-test 2111 gone\n"))
			if tc.manifest {
				put(parent+"/j/uploads/"+id+"/"+manifest.ManifestFileNameGZ, []byte("cargoship-test 2111"))
			}
			// Every object dated before the resume, as the sweep takes one a
			// stopped run left.
			sweepEndpointDenying(t, "2026-01-01T00:00:00.000Z", func(*http.Request) bool { return false })

			out, err := resumeOut(t, id)
			t.Setenv("AWS_ENDPOINT_URL", substrateURL)
			cargoconfig.ClearGlobalCache()
			if tc.manifest {
				// #2381: that manifest is this upload ID's, under the prefix as
				// path.Join cleans it, so the resume is refused before it stores
				// anything, and nothing is deleted.
				require.Error(t, err, out)
				assert.Contains(t, err.Error(), "refusing to resume upload "+id+" under s3://"+e.bucket+"/"+prefix+
					": it is complete under s3://"+e.bucket+"/"+parent+"/j, another spelling of this prefix")
				for _, k := range []string{leftover, copied} {
					_, err = e.s3.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(k)})
					require.NoError(t, err, "%s is kept", k)
				}
				return
			}
			require.NoError(t, err, out)
			t.Log(out)
			_, err = e.s3.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(leftover)})
			assert.True(t, manifest.IsNotFound(err), "the stopped run's copy is swept: %v", err)
			assert.Contains(t, out, "🧹 Removed 1 object (25 B)")
			assert.Contains(t, out, "⚠️  Kept 1 file (22 B) a stopped run left in s3://"+e.bucket+"/"+parent+"/j/uploads/"+
				id+"/files/")
			assert.Contains(t, out, "slashes collapsed")
			_, err = e.s3.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(copied)})
			require.NoError(t, err, "the copy of a file the resume stored again is kept")
			assert.Equal(t, snapshotTree(t, src), restoredTree(t, e, prefix, id), "the version restores the source")
		})
	}
}
