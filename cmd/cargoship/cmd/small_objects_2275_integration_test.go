//go:build integration

package cmd

import (
	"bytes"
	"context"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
	"github.com/scttfrdmn/cargoship/pkg/aws/pricingfallback"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
)

// dataSizes is the size of each of the data objects under prefix, its
// chunks and its direct files, not its manifests.
func (e *uploadEmulator) dataSizes(t *testing.T, prefix string) []int64 {
	t.Helper()
	var sizes []int64
	p := s3.NewListObjectsV2Paginator(e.s3, &s3.ListObjectsV2Input{Bucket: aws.String(e.bucket), Prefix: aws.String(prefix + "/")})
	for p.HasMorePages() {
		page, err := p.NextPage(context.Background())
		require.NoError(t, err)
		for _, o := range page.Contents {
			if k := aws.ToString(o.Key); strings.Contains(k, "/shard-") || strings.Contains(k, "/files/") {
				sizes = append(sizes, aws.ToInt64(o.Size))
			}
		}
	}
	return sizes
}

// requireMixed fails t unless sizes hold an object under 128 KB and one of
// 128 KB or more, and their average is at least 128 KB: the mix the average
// object size bills low in STANDARD_IA (#2198), as no minimum applies to it.
func requireMixed(t *testing.T, sizes []int64) {
	t.Helper()
	var small, large, total int64
	for _, s := range sizes {
		total += s
		if s < pricingfallback.SmallObjectBytes {
			small++
		} else {
			large++
		}
	}
	require.Positive(t, small, "an object under 128 KB: %v", sizes)
	require.Positive(t, large, "an object of 128 KB or more: %v", sizes)
	require.GreaterOrEqual(t, total/int64(len(sizes)), int64(pricingfallback.SmallObjectBytes), "an average of 128 KB or more: %v", sizes)
}

// billedAtMinimum is what S3 bills objects of sizes at in a class whose
// minimum billable size is 128 KB.
func billedAtMinimum(sizes []int64) int64 {
	var billed int64
	for _, s := range sizes {
		billed += max(s, pricingfallback.SmallObjectBytes)
	}
	return billed
}

// assertMonthAtMinimum checks that a calendar month of en, the one after
// its start, costs what S3 bills its objects of sizes at in STANDARD_IA:
// each at no less than 128 KB.
func assertMonthAtMinimum(t *testing.T, en cost.AccrualEntry, sizes []int64) {
	t.Helper()
	start := en.Start.UTC()
	from := time.Date(start.Year(), start.Month()+1, 1, 0, 0, 0, 0, time.UTC)
	got := en.Cost(from, from.AddDate(0, 1, 0)).Storage
	gb := float64(billedAtMinimum(sizes)) / (1 << 30)
	assert.InDelta(t, gb*en.Rate.List, got.ListCost, 1e-12, "a month of %d objects, each billed at least 128 KB", len(sizes))
	assert.InDelta(t, gb*en.Rate.Net, got.NetCost, 1e-12)
}

// mixedArchive is a legacy archive's files that migrate stores as chunks
// of mixed sizes: the scanner chunks 1,000 files at a time, so 12 MiB of
// incompressible files and 988 compressible ones of 4 KB are its first
// batch, and one more 4 KB file its second, a chunk of its own.
func mixedArchive() map[string]string {
	r := rand.New(rand.NewSource(2275))
	files := map[string]string{}
	for i := range 12 {
		b := make([]byte, 1<<20)
		_, _ = r.Read(b)
		files[fmt.Sprintf("a/f%02d.bin", i)] = string(b)
	}
	for i := range 988 {
		files[fmt.Sprintf("m/f%04d.txt", i)] = strings.Repeat("x", 4<<10)
	}
	files["z/last.txt"] = strings.Repeat("y", 4<<10)
	return files
}

// TestMigrate_RecordsEachChunkAtTheClassMinimum pins #2275 for migrate. Its
// record was priced on the chunks' average size, which bills a mix of small
// and large chunks in STANDARD_IA low: the average is over 128 KB, so no
// minimum applied, though S3 bills each small chunk at 128 KB. The record
// now counts the chunks under 128 KB, from the run's sizes of them, and a
// month of its entry costs what S3 bills each chunk.
func TestMigrate_RecordsEachChunkAtTheClassMinimum(t *testing.T) {
	e := newUploadEmulator(t)
	useBudgetStore(t)
	t.Setenv("AWS_ENDPOINT_URL_PRICING", "http://127.0.0.1:1") // the fallback table's prices
	const project = "small-objects-2275-migrate"
	key := fmt.Sprintf("legacy/mixed-2275-%d.tar.gz", time.Now().UnixNano())
	putLegacyArchive(t, e, key, mixedArchive())
	prefix := fmt.Sprintf("migrate-mixed-2275-%d", time.Now().UnixNano())
	out, err := e.runMigrate(t, key, prefix, "--project", project, "--storage-class", "STANDARD_IA")
	require.NoError(t, err, out)
	sizes := e.dataSizes(t, prefix)
	requireMixed(t, sizes)

	entries := projectEntries(t, project)
	require.Len(t, entries, 1, "one class, one entry")
	en := entries[0]
	assert.Equal(t, cargoconfig.StorageClassStandardIA, en.Class)
	if assert.NotNil(t, en.Small, "the record counts the chunks under 128 KB") {
		assert.Equal(t, pricingfallback.SmallObjectsOf(sizes...), *en.Small)
	}
	assertMonthAtMinimum(t, en, sizes)
}

// TestResume_BooksTheEarlyDeletionOfEachSweptObjectAtTheClassMinimum pins
// #2275 for the resume's sweep. Its record counts what the sweep deleted
// from a class with a minimum storage duration, and closes it, booking the
// rest of the minimum (#2043 review M1). That class was billed on its
// objects' average size, as the sweep counted no object's size, so a mix of
// small and large objects deleted from STANDARD_IA booked their early
// deletion low. The sweep counts each object it deletes, at the size S3
// lists it at, and the record its small objects.
func TestResume_BooksTheEarlyDeletionOfEachSweptObjectAtTheClassMinimum(t *testing.T) {
	e := newUploadEmulator(t)
	useBudgetStore(t)
	t.Setenv("AWS_ENDPOINT_URL_PRICING", "http://127.0.0.1:1") // the fallback table's prices
	src := interruptedSource(t)
	prefix := fmt.Sprintf("resume-sweep-small-2275-%d", time.Now().UnixNano())
	id := fmt.Sprintf("20261215-%016x", time.Now().UnixNano())
	e.interruptedUploadWith(t, src, prefix, id, func(cfg *pipeline.PipelineConfig) { cfg.ProjectID = "sweep2275" })
	runBudgetCmd(t, "set", "sweep2275", "--volume", "1")

	// What a stopped run left in STANDARD_IA, a class the upload stores
	// nothing else in: two objects under 128 KB and one over.
	base := manifest.UploadKey(prefix, id, "")
	left := map[string]int64{base + "shard-1/chunk-999.tar.zst": 3000, base + "shard-0/chunk-998.tar.zst": 2000,
		base + "shard-1/chunk-996.tar.zst": 1 << 20}
	var sizes []int64
	for key, size := range left {
		_, err := e.s3.PutObject(context.Background(), &s3.PutObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(key),
			Body: bytes.NewReader(bytes.Repeat([]byte{'l'}, int(size))), StorageClass: types.StorageClassStandardIa})
		require.NoError(t, err)
		sizes = append(sizes, size)
	}
	requireMixed(t, sizes)
	sweepEndpoint(t, "2026-01-01T00:00:00.000Z", false, false)

	out, err := resumeOut(t, id)
	require.NoError(t, err, out)
	gone, _ := e.present(t, prefix, leftovers{objects: left})
	require.Empty(t, gone, "the sweep deletes what the stopped run left")

	var en *cost.AccrualEntry
	for _, x := range ledgerEntriesOf(t, id) {
		if x.Class == cargoconfig.StorageClassStandardIA {
			en = &x
		}
	}
	require.NotNil(t, en, "the record counts what the sweep deleted from STANDARD_IA: %s", out)
	require.Len(t, en.Closes, 1, "the sweep's deletion closes it")
	if assert.NotNil(t, en.Small, "the record counts the swept objects under 128 KB") {
		assert.Equal(t, pricingfallback.SmallObjectsOf(sizes...), *en.Small)
	}
	// Its early deletion is the rest of 30 days of each object billed at no
	// less than 128 KB; on their average, which is over 128 KB, it is the
	// rest of 30 days of their bytes.
	booked := en.Cost(en.Start, en.Start.AddDate(1, 0, 0)).EarlyDeletion
	averaged := *en
	averaged.Small = nil
	onAverage := averaged.Cost(en.Start, en.Start.AddDate(1, 0, 0)).EarlyDeletion
	require.Positive(t, onAverage.ListCost)
	var total int64
	for _, s := range sizes {
		total += s
	}
	assert.InDelta(t, float64(billedAtMinimum(sizes))/float64(total), booked.ListCost/onAverage.ListCost, 1e-9,
		"each object's early deletion at no less than 128 KB")
}

// mixedInterruptedSource is interruptedSource's 3,000 files, of which the
// scanner's first batch of 1,000 is tiny, compressible files, which make a
// chunk under 128 KB, and the rest are incompressible 4 KB files, which
// make chunks of about 4 MiB.
func mixedInterruptedSource(t *testing.T) string {
	t.Helper()
	src := t.TempDir()
	r := rand.New(rand.NewSource(2275))
	for i := range interruptedFiles {
		name, body := fmt.Sprintf("f%04d.dat", i), make([]byte, 4<<10)
		if i < 1000 {
			name, body = fmt.Sprintf("a%04d.txt", i), []byte(fmt.Sprintf("cargoship-test 2275 %04d\n", i))
		} else {
			_, _ = r.Read(body)
		}
		require.NoError(t, os.WriteFile(filepath.Join(src, name), body, 0o600))
	}
	return src
}

// TestResume_BooksEachReplacedChunkAtTheClassMinimum pins #2275 for the
// chunks a resume stores again and deletes (deleteReplaced, #2049). Its
// record counts them in their class, and closes them, booking the rest of
// the class's minimum duration, and the class was billed on its objects'
// average size, as deleteReplaced counted no chunk's size: a mix of small
// and large chunks in STANDARD_IA was billed low. It counts each one it
// deletes, at what S3 stores of it, and the record the small ones, with
// those of the chunks the resume stored and found.
func TestResume_BooksEachReplacedChunkAtTheClassMinimum(t *testing.T) {
	e := newUploadEmulator(t)
	useBudgetStore(t)
	t.Setenv("AWS_ENDPOINT_URL_PRICING", "http://127.0.0.1:1") // the fallback table's prices
	src := mixedInterruptedSource(t)
	prefix := fmt.Sprintf("resume-replaced-small-2275-%d", time.Now().UnixNano())
	id := fmt.Sprintf("20261215-%016x", time.Now().UnixNano())
	e.interruptedUploadWith(t, src, prefix, id, func(cfg *pipeline.PipelineConfig) {
		cfg.ProjectID, cfg.S3StorageClass = "replaced2275", "STANDARD_IA"
	})
	runBudgetCmd(t, "set", "replaced2275", "--volume", "1")
	ctx := context.Background()
	partial, err := manifest.DownloadPartialManifestFromS3(ctx, e.s3, e.bucket, prefix, id)
	require.NoError(t, err)
	require.NotEmpty(t, partial.Chunks, "the interrupted run stored a chunk")
	replaced := partial.Chunks[0]
	var victim string
	for _, f := range partial.Files {
		if f.S3Key == replaced.S3Key {
			victim = f.Path
			break
		}
	}
	require.NotEmpty(t, victim, "the stored chunk holds a file")
	path := filepath.FromSlash(victim)
	if !filepath.IsAbs(path) {
		path = filepath.Join(src, path)
	}
	require.NoError(t, os.WriteFile(path, []byte("cargoship-test 2275 changed since the run stored it\n"), 0o600))
	later := time.Now().Add(time.Hour)
	require.NoError(t, os.Chtimes(path, later, later))
	key := manifest.NormalizePrefix(prefix) + "/" + replaced.S3Key
	head, err := e.s3.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(key)})
	require.NoError(t, err, "the stored chunk, before the resume replaces it")

	out, err := resumeOut(t, id)
	require.NoError(t, err, out)
	kept, _ := e.present(t, prefix, leftovers{objects: map[string]int64{key: 0}})
	require.Empty(t, kept, "the resume deletes the chunk it stored again")
	sizes := append(e.dataSizes(t, prefix), aws.ToInt64(head.ContentLength))
	requireMixed(t, sizes)

	cargoconfig.ClearGlobalCache()
	entries := ledgerEntriesOf(t, id)
	require.Len(t, entries, 1, "the upload's one class")
	en := entries[0]
	assert.Equal(t, cargoconfig.StorageClassStandardIA, en.Class)
	require.Len(t, en.Closes, 1, "the replaced chunk's deletion closes it")
	if assert.NotNil(t, en.Small, "the record counts the chunks under 128 KB, the replaced one's too") {
		assert.Equal(t, pricingfallback.SmallObjectsOf(sizes...), *en.Small)
	}
	booked := en.Cost(en.Start, en.Start.AddDate(1, 0, 0))
	averaged := en
	averaged.Small = nil
	onAverage := averaged.Cost(en.Start, en.Start.AddDate(1, 0, 0))
	assert.Greater(t, booked.Storage.ListCost+booked.EarlyDeletion.ListCost,
		onAverage.Storage.ListCost+onAverage.EarlyDeletion.ListCost, "each chunk billed at no less than 128 KB")
}
