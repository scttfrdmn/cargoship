//go:build integration

package cmd

import (
	"context"
	"fmt"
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

// ledgerEntriesOf is the budget ledger's entries of upload id.
func ledgerEntriesOf(t *testing.T, id string) []cost.AccrualEntry {
	t.Helper()
	mgr, err := loadCostManager(context.Background())
	require.NoError(t, err)
	var of []cost.AccrualEntry
	for _, en := range mgr.AccrualLedger().Entries {
		if en.UploadID == id {
			of = append(of, en)
		}
	}
	return of
}

// assertRecordedOnce checks that the budget ledger holds one entry of upload
// id, stored under prefix, for project: bytes of files in class, in as many
// objects as its final manifest names, where it is stored.
func (e *uploadEmulator) assertRecordedOnce(t *testing.T, prefix, id, project string, class cargoconfig.StorageClass,
	bytes int64) {
	t.Helper()
	entries := ledgerEntriesOf(t, id)
	require.Len(t, entries, 1, "upload %s must be recorded, once", id)
	en := entries[0]
	m, err := manifest.DownloadFromS3(context.Background(), e.s3, e.bucket, prefix, id)
	require.NoError(t, err)
	objects := int64(m.TotalChunks)
	if m.IsDirectUpload() {
		n, _ := m.DirectObjects()
		objects = int64(n)
	}
	require.Positive(t, objects)
	assert.Equal(t, project, en.Project)
	assert.Equal(t, cost.UploadLocation(e.bucket, prefix), en.Location)
	assert.Equal(t, class, en.Class)
	assert.Equal(t, bytes, en.RawBytes, "the upload's files, as a resume records them (#1438)")
	assert.Equal(t, objects, en.Objects)
}

// lostCostFiles is a source of two files.
var lostCostFiles = map[string]string{"a.txt": "cargoship-test a\n", "sub/b.txt": "cargoship-test b, the second file\n"}

// lostCostBytes is the bytes of files.
func lostCostBytes(files map[string]string) int64 {
	var n int64
	for _, body := range files {
		n += int64(len(body))
	}
	return n
}

// loseUploadsManifestResponse runs first, an upload of src to prefix, through
// a proxy that stores its final manifest and loses the response, and the
// response to every retry, and fails the reads of it back. It returns the
// upload's ID, which the run recorded nothing of, and points the commands at
// the emulator again.
func (e *uploadEmulator) loseUploadsManifestResponse(t *testing.T, src, prefix string,
	first func(t *testing.T, e *uploadEmulator, src, prefix string) (string, error)) string {
	t.Helper()
	lp := newLostManifestProxy(t, e, prefix, true)
	t.Setenv("AWS_ENDPOINT_URL", lp.url)
	out, err := first(t, e, src, prefix)
	require.Error(t, err, out)
	require.Contains(t, err.Error(), "may or may not be stored", out)
	key, _, stored, _ := lp.counts()
	require.True(t, stored, "the proxy must have stored the manifest")
	id := newUploadIn(prefix, key)
	require.NotEmpty(t, id)
	require.Empty(t, ledgerEntriesOf(t, id), "the run that lost the response records nothing")
	// The S3 client is cached by bucket and region, not endpoint.
	t.Setenv("AWS_ENDPOINT_URL", substrateURL)
	cargoconfig.ClearGlobalCache()
	return id
}

// TestResumes_RecordAnUploadWhoseManifestResponseWasLost pins #1934 for the
// resumes. An upload whose final manifest S3 stored, but whose response was
// lost, and the response to every retry, fails before it records its cost.
// The resume its error advises found it completed and recorded nothing
// either, so the upload accrued no cost at all. The resume records it now,
// from its manifest as stored, once: the next resume finds its entry.
func TestResumes_RecordAnUploadWhoseManifestResponseWasLost(t *testing.T) {
	uploadFirst := func(t *testing.T, e *uploadEmulator, src, prefix string) (string, error) {
		return e.upload(t, src, prefix, "--project", "p")
	}
	uploadResume := func(t *testing.T, e *uploadEmulator, src, prefix, _ string) (string, error) {
		return e.upload(t, src, prefix, "--project", "p", "--resume")
	}
	for _, tc := range []struct {
		name   string
		first  func(t *testing.T, e *uploadEmulator, src, prefix string) (string, error)
		resume func(t *testing.T, e *uploadEmulator, src, prefix, id string) (string, error)
		// marked marks the upload's local state completed first, as a run
		// that found the upload stored, and couldn't record it, leaves it.
		marked bool
	}{
		{name: "upload --resume", first: uploadFirst, resume: uploadResume},
		{name: "upload --resume of a state marked completed", first: uploadFirst, resume: uploadResume, marked: true},
		{name: "cargoship resume", first: uploadFirst,
			resume: func(t *testing.T, _ *uploadEmulator, _, _, id string) (string, error) {
				return runResumeCmd(t, id)
			}},
		{name: "create upload --resume",
			first: func(t *testing.T, e *uploadEmulator, src, prefix string) (string, error) {
				return e.createUpload(t, src, "--prefix", prefix, "--project", "p")
			},
			resume: func(t *testing.T, e *uploadEmulator, src, prefix, id string) (string, error) {
				return e.createUpload(t, src, "--prefix", prefix, "--project", "p", "--resume", "--upload-id", id)
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			useBudgetStore(t)
			runBudgetCmd(t, "set", "p", "--volume", "1")
			src := writeSourceTree(t, lostCostFiles)
			prefix := fmt.Sprintf("lost-cost-1934-%d", time.Now().UnixNano())
			id := e.loseUploadsManifestResponse(t, src, prefix, tc.first)
			if tc.marked {
				require.NoError(t, resume.MarkCompleted(id))
			}

			out, err := tc.resume(t, e, src, prefix, id)
			require.NoError(t, err, out)
			require.Contains(t, out, "already completed", "the resume must have found the upload stored")
			e.assertRecordedOnce(t, prefix, id, "p", cargoconfig.StorageClassStandard, lostCostBytes(lostCostFiles))

			out, err = tc.resume(t, e, src, prefix, id)
			require.NoError(t, err, out)
			e.assertRecordedOnce(t, prefix, id, "p", cargoconfig.StorageClassStandard, lostCostBytes(lostCostFiles))
		})
	}
}

// TestResumes_RecordALostUploadInTheClassItWasStoredIn: the record is of the
// upload as it was stored, in the class its state records, not the class
// this run would store a new upload in.
func TestResumes_RecordALostUploadInTheClassItWasStoredIn(t *testing.T) {
	e := newUploadEmulator(t)
	useBudgetStore(t)
	runBudgetCmd(t, "set", "p", "--volume", "1")
	src := writeSourceTree(t, lostCostFiles)
	prefix := fmt.Sprintf("lost-cost-class-1934-%d", time.Now().UnixNano())
	id := e.loseUploadsManifestResponse(t, src, prefix,
		func(t *testing.T, e *uploadEmulator, src, prefix string) (string, error) {
			return e.upload(t, src, prefix, "--project", "p", "--storage-class", "STANDARD_IA")
		})

	out, err := e.upload(t, src, prefix, "--project", "p", "--resume")
	require.NoError(t, err, out)
	require.Contains(t, out, "already completed", "the resume must have found the upload stored")
	e.assertRecordedOnce(t, prefix, id, "p", cargoconfig.StorageClassStandardIA, lostCostBytes(lostCostFiles))
}

// TestResumes_DontRecordAnUploadThisMachineHasNoStateOf: a resume records
// only an upload this machine's resume state names. One that ran on another
// host is that host's to record, so recording it here counted it twice.
func TestResumes_DontRecordAnUploadThisMachineHasNoStateOf(t *testing.T) {
	e := newUploadEmulator(t)
	useBudgetStore(t)
	runBudgetCmd(t, "set", "p", "--volume", "1")
	src := writeSourceTree(t, lostCostFiles)
	prefix := fmt.Sprintf("lost-cost-nostate-1934-%d", time.Now().UnixNano())
	id := e.loseUploadsManifestResponse(t, src, prefix,
		func(t *testing.T, e *uploadEmulator, src, prefix string) (string, error) {
			return e.createUpload(t, src, "--prefix", prefix, "--project", "p")
		})
	require.NoError(t, resume.DeleteState(id))

	out, err := e.createUpload(t, src, "--prefix", prefix, "--project", "p", "--resume", "--upload-id", id)
	require.NoError(t, err, out)
	require.Contains(t, out, "already completed", "the resume must have found the upload stored")
	assert.Empty(t, ledgerEntriesOf(t, id), "no state of the upload is on this machine")
}

// lostCycles are the two cycles: cycle runs one cycle of src to prefix with
// client, the S3 client a ghostship cycle is given (sync builds its own, at
// AWS_ENDPOINT_URL), as a dry run with dryRun.
var lostCycles = []struct {
	name  string
	cycle func(t *testing.T, e *uploadEmulator, src, prefix string, client *s3.Client, dryRun bool) error
}{
	{"sync", func(t *testing.T, e *uploadEmulator, src, prefix string, _ *s3.Client, dryRun bool) error {
		args := []string{"--project", "p"}
		if dryRun {
			args = append(args, "--dry-run")
		}
		return runSyncCmd(t, e, src, prefix, args...)
	}},
	{"a ghostship cycle", func(t *testing.T, e *uploadEmulator, src, prefix string, client *s3.Client, dryRun bool) error {
		ctx := context.Background()
		mgr, err := loadCostManager(ctx)
		require.NoError(t, err)
		abs, err := filepath.Abs(src)
		require.NoError(t, err)
		res, err := runOneSync(ctx, syncRunParams{s3Client: client, bucket: e.bucket, prefix: prefix, sourcePath: abs,
			region: testRegion, writerID: "w-lost", projectID: "p", storageClass: "STANDARD", shardCount: 2,
			shardStrategy: "round-robin", costMgr: mgr, dryRun: dryRun})
		if err == nil {
			assert.Empty(t, res.CostNote)
		}
		return err
	}},
}

// TestCycles_RecordAVersionWhoseManifestResponseWasLost pins #1934 for sync
// and a ghostship cycle. A cycle whose version's final manifest S3 stored,
// but whose response was lost, fails before it records its cost. The next
// cycle finds that version stored and builds on it, and recorded nothing
// either. It records it now, from the version's manifest as stored, once. A
// dry run records nothing.
func TestCycles_RecordAVersionWhoseManifestResponseWasLost(t *testing.T) {
	for _, tc := range lostCycles {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			useBudgetStore(t)
			runBudgetCmd(t, "set", "p", "--volume", "1")
			files := map[string]string{"a.txt": lostCostFiles["a.txt"], "sub/b.txt": lostCostFiles["sub/b.txt"]}
			src := writeSourceTree(t, files)
			prefix := fmt.Sprintf("lost-cycle-1934-%d", time.Now().UnixNano())
			require.NoError(t, tc.cycle(t, e, src, prefix, e.s3, false))
			ids := syncUploadIDs(t, e, prefix)
			require.Len(t, ids, 1)
			v1 := ids[0]
			require.Len(t, ledgerEntriesOf(t, v1), 1, "the first cycle records its version")

			// The second cycle uploads the changed a.txt, then loses the
			// response to its manifest's write, and can't read it back.
			lp := newLostManifestProxy(t, e, prefix, true, v1)
			t.Setenv("AWS_ENDPOINT_URL", lp.url)
			changed := "cargoship-test a, version two, longer\n"
			touchFile(t, src, "a.txt", changed, time.Now().Add(-time.Hour))
			proxied := s3.New(e.s3.Options(), func(o *s3.Options) { o.BaseEndpoint = aws.String(lp.url) })
			err := tc.cycle(t, e, src, prefix, proxied, false)
			require.Error(t, err)
			require.Contains(t, err.Error(), "may or may not be stored")
			key, _, stored, _ := lp.counts()
			require.True(t, stored, "the proxy must have stored the new version's manifest")
			v2 := newUploadIn(prefix, key, v1)
			require.NotEmpty(t, v2)
			require.Empty(t, ledgerEntriesOf(t, v2), "the cycle that lost the response records nothing")

			// The next cycles, on a working network, build on v2, and have
			// nothing to upload.
			t.Setenv("AWS_ENDPOINT_URL", substrateURL)
			cargoconfig.ClearGlobalCache()
			require.NoError(t, tc.cycle(t, e, src, prefix, e.s3, true))
			require.Empty(t, ledgerEntriesOf(t, v2), "a dry run records nothing")
			for range 2 {
				require.NoError(t, tc.cycle(t, e, src, prefix, e.s3, false))
				assert.ElementsMatch(t, []string{v1, v2}, syncUploadIDs(t, e, prefix), "the cycle has nothing new to record")
				e.assertRecordedOnce(t, prefix, v2, "p", cargoconfig.StorageClassStandard, int64(len(changed)))
				assert.Len(t, ledgerEntriesOf(t, v1), 1)
			}
		})
	}
}

// TestCycles_DontRecordAVersionThisMachineHasNoStateOf: a cycle records the
// version it builds on only when this machine's resume state names it. Here
// the version completed before there was a budget store to record it into,
// as a version another writer stored isn't this one's to record.
func TestCycles_DontRecordAVersionThisMachineHasNoStateOf(t *testing.T) {
	for _, tc := range lostCycles {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			useBudgetStore(t)
			src := writeSourceTree(t, lostCostFiles)
			prefix := fmt.Sprintf("lost-cycle-nostate-1934-%d", time.Now().UnixNano())
			require.NoError(t, runSyncCmd(t, e, src, prefix)) // no project, and no store: nothing records it
			ids := syncUploadIDs(t, e, prefix)
			require.Len(t, ids, 1)
			require.Empty(t, ledgerEntriesOf(t, ids[0]))

			runBudgetCmd(t, "set", "p", "--volume", "1")
			require.NoError(t, tc.cycle(t, e, src, prefix, e.s3, false))
			assert.Equal(t, ids, syncUploadIDs(t, e, prefix), "the cycle has nothing new to record")
			assert.Empty(t, ledgerEntriesOf(t, ids[0]), "no state of the version is on this machine")
		})
	}
}
