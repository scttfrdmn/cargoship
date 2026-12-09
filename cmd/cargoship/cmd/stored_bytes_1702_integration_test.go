//go:build integration

package cmd

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
)

// assertPricedOnWhatS3Stores checks that the accrual entries of each upload
// the ledger holds under prefix record what S3 stores of it in each class
// (StoredBytes), which its storage is priced on (#1702): the sizes of its
// data objects in that class, by HeadObject, every object under its
// uploads/<id>/ but its manifests. Before, no record site set it, so a
// chunked upload's storage was priced on its files' bytes.
func (e *uploadEmulator) assertPricedOnWhatS3Stores(t *testing.T, prefix string) {
	t.Helper()
	mgr, err := loadCostManager(context.Background())
	require.NoError(t, err)
	recorded := map[string]map[cargoconfig.StorageClass]int64{}
	for _, en := range mgr.AccrualLedger().Entries {
		if recorded[en.UploadID] == nil {
			recorded[en.UploadID] = map[cargoconfig.StorageClass]int64{}
		}
		recorded[en.UploadID][en.Class] += en.StoredBytes
	}
	require.NotEmpty(t, recorded, "the upload must be recorded")
	for id, byClass := range recorded {
		base := manifest.UploadsPrefix(prefix) + id + "/"
		s3Has := map[cargoconfig.StorageClass]int64{}
		for _, key := range e.keys(t, strings.TrimSuffix(manifest.NormalizePrefix(prefix), "/")) {
			if !strings.HasPrefix(key, base) || !strings.Contains(strings.TrimPrefix(key, base), "/") { // a manifest
				continue
			}
			h, err := e.s3.HeadObject(context.Background(), &s3.HeadObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(key)})
			require.NoError(t, err, key)
			class := cargoconfig.StorageClass(h.StorageClass)
			if class == "" {
				class = cargoconfig.StorageClassStandard
			}
			s3Has[class] += aws.ToInt64(h.ContentLength)
		}
		require.NotEmpty(t, s3Has, "upload %s's data is stored under %s", id, base)
		assert.Equal(t, s3Has, byClass, "upload %s's entries record what S3 stores of it in each class", id)
	}
}

// storedChunks is what S3 stores of upload id's chunks under prefix, its
// objects and their sizes, by HeadObject: the bytes the budget prices their
// storage on (#1702), where heldUnder counts the files' bytes they hold.
func (e *uploadEmulator) storedChunks(t *testing.T, prefix, id string) (objects, stored int64) {
	t.Helper()
	ctx := context.Background()
	pager := s3.NewListObjectsV2Paginator(e.s3, &s3.ListObjectsV2Input{Bucket: aws.String(e.bucket),
		Prefix: aws.String(manifest.UploadKey(prefix, id, ""))})
	for pager.HasMorePages() {
		page, err := pager.NextPage(ctx)
		require.NoError(t, err)
		for _, o := range page.Contents {
			key := aws.ToString(o.Key)
			if !strings.Contains(key, "/chunk-") {
				continue
			}
			h, err := e.s3.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(key)})
			require.NoError(t, err, key)
			objects++
			stored += aws.ToInt64(h.ContentLength)
		}
	}
	return objects, stored
}

// TestResume_AChunkOfUnprovenSizeIsRecordedRaw pins #2094's review, item 2:
// a resume that skips a stored chunk whose partial-manifest entry doesn't
// prove its size, as a writer that fell back to the estimate left it (#971),
// counted the chunk at its files' bytes as what S3 stores, so the entry was
// measured. Its files compress, so that is far above what S3 lists, and
// reconcile booked the difference deleted, with GLACIER_IR's early-deletion
// charge for data nobody deleted. The entry is recorded raw instead, which
// reconcile measures. A raw entry's correction books deleted only the
// objects the listing doesn't find (#2110), and here none is gone.
func TestResume_AChunkOfUnprovenSizeIsRecordedRaw(t *testing.T) {
	e := newUploadEmulator(t)
	useBudgetStore(t)
	t.Setenv("AWS_ENDPOINT_URL_PRICING", "http://127.0.0.1:1") // the table's prices
	src := compressibleInterruptedSource(t)
	prefix := fmt.Sprintf("resume-2094-%d", time.Now().UnixNano())
	id := fmt.Sprintf("20261208-%016x", time.Now().UnixNano())
	e.interruptedUploadWith(t, src, prefix, id, func(cfg *pipeline.PipelineConfig) {
		cfg.ProjectID, cfg.S3StorageClass = "p", "GLACIER_IR"
	})
	e.stripChunkProofs(t, prefix, id)
	runBudgetCmd(t, "set", "p", "--volume", "1")
	out, err := runResumeCmd(t, id)
	require.NoError(t, err, out)

	entries := openEntriesOf(t, id)
	require.Len(t, entries, 1, "one class")
	en := entries[cargoconfig.StorageClassGlacierIR]
	require.Positive(t, en.RawBytes)
	assert.Zero(t, en.StoredBytes, "what S3 stores of the skipped chunk isn't known, so the entry is raw")

	out, err = reconcileCLI(t, "p", "--location", "s3://"+e.bucket+"/"+prefix, "--apply")
	require.NoError(t, err, out)
	assert.NotContains(t, out, "early deletion", "nothing was deleted")
	en = openEntriesOf(t, id)[cargoconfig.StorageClassGlacierIR]
	require.NotEmpty(t, en.Closes, "reconcile measures the entry\n%s", out)
	for _, c := range en.Closes {
		assert.Equal(t, cost.CloseReconcile, c.Reason)
		assert.Zero(t, c.StoredBytes, "no bytes booked deleted\n%s", out)
		assert.Zero(t, c.Objects, "no objects booked deleted\n%s", out)
	}
	objects, stored := e.storedChunks(t, prefix, id)
	last := en.Closes[len(en.Closes)-1]
	assert.Equal(t, []int64{stored, objects}, []int64{last.RemainingBytes, last.RemainingObjects},
		"measured: what S3 lists of the upload")
	assert.Less(t, stored, en.RawBytes, "the chunks compress, so S3 stores less than the raw size")
}

// compressibleInterruptedSource is interruptedSource's tree of 3,000 4 KiB
// files, each of which compresses.
func compressibleInterruptedSource(t *testing.T) string {
	t.Helper()
	src := t.TempDir()
	for i := 0; i < interruptedFiles; i++ {
		body := fmt.Sprintf("cargoship-test resume-2094 %04d\n", i)
		body += strings.Repeat("z", 4<<10-len(body))
		require.NoError(t, os.WriteFile(filepath.Join(src, fmt.Sprintf("f%04d.dat", i)), []byte(body), 0o600))
	}
	return src
}

// stripChunkProofs rewrites upload id's partial manifest under prefix with
// no chunk entry proving its size, no checksum and no frames, as a writer
// that fell back to the estimate recorded it (#971).
func (e *uploadEmulator) stripChunkProofs(t *testing.T, prefix, id string) {
	t.Helper()
	ctx := context.Background()
	m, err := manifest.DownloadPartialManifestFromS3(ctx, e.s3, e.bucket, prefix, id)
	require.NoError(t, err)
	require.NotEmpty(t, m.Chunks, "the interrupted run stored a chunk")
	for i := range m.Chunks {
		c := &m.Chunks[i]
		require.Positive(t, manifest.StoredChunkSize(c, m.Version), "chunk %s's entry proves its size to begin with", c.S3Key)
		c.Checksum, c.Frames = "", nil
	}
	data, err := m.ToJSONCompressed()
	require.NoError(t, err)
	_, err = e.s3.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(e.bucket),
		Key: aws.String(manifest.UploadKey(prefix, id, manifest.PartialManifestFileNameGZ)), Body: bytes.NewReader(data)})
	require.NoError(t, err)
}
