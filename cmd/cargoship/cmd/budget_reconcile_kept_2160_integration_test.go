//go:build integration

package cmd

import (
	"context"
	"fmt"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// saveInterruptedState2160 is saveInterruptedState for a direct upload of
// project p, so the resume books its entry in the budget store.
func (e *uploadEmulator) saveInterruptedState2160(t *testing.T, src, prefix, uploadID string) {
	t.Helper()
	abs, err := filepath.Abs(src)
	require.NoError(t, err)
	st := &resume.UploadState{
		UploadID: uploadID, StartTime: time.Now(), LastSave: time.Now(),
		SourceDir: abs, Bucket: e.bucket, Prefix: manifest.NormalizePrefix(prefix), Region: testRegion,
		TotalFiles: 2, CompletedFiles: 0,
		Settings: &resume.UploadSettings{FileChecksums: true, TransferMode: resume.TransferModeDirect, ProjectID: "p"},
	}
	require.NoError(t, resume.SaveState(st))
	t.Cleanup(func() { _ = resume.RemoveStateAsAsked(uploadID) })
}

// TestBudgetReconcile_CountsWhatAResumeKeptUnderThePrefixCleaned pins #2160
// end to end. A direct run before #2052 under x//j stored its files under
// the prefix cleaned, at x/j/uploads/<id>/files/, and one that stopped
// before its first partial-manifest save left there two files the source no
// longer has: gone.txt, and wp/uploads/2024/old.jpg, whose key holds an
// upload root below the upload's own (#2125 review B1′). The resume with
// #2052 sweeps that root (#2111). It deletes gone.txt, and keeps and books
// old.jpg, which may be the file of an upload stored inside files/ whose
// manifest is under another spelling of its prefix (keptNested). Reconcile
// counted under the prefix cleaned only the files the manifest records
// there and their copies (#2149), so its resize booked old.jpg deleted,
// early deletion with it, while S3 still bills it. It counts it now, as the
// resume booked it, so the entry agrees with the listing.
//
// When S3 denied the resume the check of old.jpg's root for a manifest, the
// resume kept and booked both files (keptUnchecked). Reconcile can check that
// root, but gone.txt, neither a file the manifest records nor a copy of one,
// is still stored, and a resume may have kept and booked it, or not. It
// holds the upload (manifest_only), with a warning naming gone.txt and how
// to remove it, and leaves the entry as the resume booked it. Once gone.txt
// is deleted, it counts old.jpg and the files, and books gone.txt's
// deletion.
func TestBudgetReconcile_CountsWhatAResumeKeptUnderThePrefixCleaned(t *testing.T) {
	const nestedBody, goneBody = "cargoship-test 2160 nested\n", "cargoship-test 2160 gone\n"
	for i, tc := range []struct {
		name      string
		unchecked bool // S3 denies the resume the check of old.jpg's root
	}{
		{name: "a file in an upload root below the upload's own that holds no manifest"},
		{name: "files in a root the resume couldn't check", unchecked: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			deletionStore(t)
			ctx := context.Background()
			src := writeSourceTree(t, map[string]string{"a.txt": "cargoship-test 2160 a\n", "b.txt": "cargoship-test 2160 b\n"})
			parent := fmt.Sprintf("reconcile-kept-2160-%d-%d", i, time.Now().UnixNano())
			prefix := parent + "//j"
			id := fmt.Sprintf("20261210-%016x", time.Now().UnixNano())
			e.saveInterruptedState2160(t, src, prefix, id)
			root := parent + "/j/uploads/" + id + "/files/"
			nested, gone := root+"wp/uploads/2024/old.jpg", root+"gone.txt"
			e.putObject(t, nested, nestedBody)
			e.putObject(t, gone, goneBody)
			// Every object dated before the resume, as the sweep takes one a
			// stopped run left.
			sweepEndpointDenying(t, "2026-01-01T00:00:00.000Z", func(r *http.Request) bool {
				return tc.unchecked && r.Method == http.MethodGet &&
					r.URL.Query().Get("prefix") == root+"wp/uploads/2024/manifest."
			})

			out, err := resumeOut(t, id)
			require.NoError(t, err, out)
			t.Log(out)
			t.Setenv("AWS_ENDPOINT_URL", substrateURL)
			cargoconfig.ClearGlobalCache()
			stored := func(key string) bool {
				t.Helper()
				_, err := e.s3.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(key)})
				if manifest.IsNotFound(err) {
					return false
				}
				require.NoError(t, err, key)
				return true
			}
			require.True(t, stored(nested), "the resume keeps old.jpg")
			kept := int64(len(nestedBody))
			if tc.unchecked {
				require.True(t, stored(gone), "the resume couldn't check, so it keeps gone.txt")
				require.Contains(t, out, "the resume couldn't check whether an upload's manifest is stored in a root")
				kept += int64(len(goneBody))
			} else {
				require.False(t, stored(gone), "the resume deletes gone.txt")
				require.Contains(t, out, "⚠️  Kept 1 file (27 B) a stopped run left in s3://"+e.bucket+"/"+root)
				require.Contains(t, out, "in an upload root below this upload's that holds no manifest")
			}
			std := func() cost.AccrualEntry {
				t.Helper()
				open := openEntriesOf(t, id)
				require.Len(t, open, 1)
				return open[cargoconfig.StorageClassStandard]
			}
			booked := std()
			files := int64(len("cargoship-test 2160 a\n") + len("cargoship-test 2160 b\n"))
			require.Equal(t, []int64{files + kept}, []int64{booked.PricedBytes()}, "the resume booked the files and what it kept")

			out, err = reconcileCLI(t, "p", "--apply")
			require.NoError(t, err, out)
			t.Log(out)
			assert.NotContains(t, out, "objects deleted", "nothing the resume kept is booked as deleted")
			after := std()
			assert.Empty(t, after.Closes, "the entry is left as the resume booked it")
			assert.Equal(t, booked.PricedBytes(), after.PricedBytes())
			if !tc.unchecked {
				assert.NotContains(t, out, "warning:")
				assert.Contains(t, out, "Unchanged: 1 entries agree with the listing")
				out, err = reconcileCLI(t, "p", "--apply")
				require.NoError(t, err, out)
				assert.Contains(t, out, "Nothing to change in the accrual ledger, so nothing was written to it.", "idempotent")
				return
			}
			assert.Contains(t, out, `manifest_only "`+id+`"`)
			assert.Contains(t, out, `"s3://`+e.bucket+"/"+gone+`", which is neither a file the manifest records nor a copy of one`,
				"the warning names gone.txt")
			assert.Contains(t, out, "a resume may have kept and booked it, so reconcile can't tell what the entry counts")
			assert.Contains(t, out, "If it isn't another tool's object, remove it, for example with aws s3 rm, and the next run "+
				"measures the upload; until then each run leaves the entry as booked.")

			_, err = e.s3.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(gone)})
			require.NoError(t, err)
			out, err = reconcileCLI(t, "p", "--apply")
			require.NoError(t, err, out)
			t.Log(out)
			assert.NotContains(t, out, "warning:")
			measured := std()
			require.NotEmpty(t, measured.Closes, "the entry is corrected to the size listed")
			last := measured.Closes[len(measured.Closes)-1]
			assert.Equal(t, []int64{files + int64(len(nestedBody)), booked.Objects - 1},
				[]int64{last.RemainingBytes, last.RemainingObjects}, "the files and old.jpg, not gone.txt")
		})
	}
}
