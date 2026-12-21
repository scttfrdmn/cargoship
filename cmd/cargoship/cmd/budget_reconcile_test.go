package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
)

// fakeBuckets is an S3 ListObjectsV2 of buckets of objects, a page of
// pageSize objects at a time.
type fakeBuckets struct {
	objects map[string][]s3types.Object
	missing map[string]bool
	fail    error
	denied  map[string]bool // buckets S3 denies listing (AccessDenied)
	// deniedPrefixes are the prefixes, "bucket/prefix", that S3 denies a
	// listing of (AccessDenied), as a policy whose s3:ListBucket has an
	// s3:prefix condition does.
	deniedPrefixes map[string]bool
	// deniedUnder are the beginnings, "bucket/prefix", of the prefixes S3
	// denies a listing of, as a policy that allows s3:ListBucket only for
	// p/* denies one of /p/uploads/ or /p/uploads/<id>/ (#2141).
	deniedUnder []string
	pageSize    int
	listed      []string // "bucket/prefix" of each request
	// pages is how a truncated page ends: "" with the next token,
	// "no-token" with none, "same-token" with the token it was asked for,
	// "cycle" going back to the first token it gave (A, B, A), and
	// "unflagged" with the next token but not marked truncated.
	pages string
	first *string // the first token given, for "cycle"
	// bodies holds what a GET of an object answers, by bucket and key; a
	// GET of any other answers NoSuchKey, and got is each key asked for.
	bodies map[string]map[string][]byte
	got    []string
	// kms is the KMS key ARN an object is stored under, by "bucket/key",
	// as a HEAD of it answers (#2656); outside KMS when it has none.
	kms map[string]string
}

// maxFakeRequests is how many requests a fakeBuckets answers: a listing
// that never ends fails fast, not at the test's timeout (#1903 N4).
const maxFakeRequests = 1000

func (f *fakeBuckets) ListObjectsV2(_ context.Context, in *s3.ListObjectsV2Input, _ ...func(*s3.Options)) (*s3.ListObjectsV2Output, error) {
	bucket, prefix := aws.ToString(in.Bucket), aws.ToString(in.Prefix)
	f.listed = append(f.listed, bucket+"/"+prefix)
	switch {
	case len(f.listed) > maxFakeRequests:
		return nil, fmt.Errorf("fakeBuckets: more than %d requests, a listing that doesn't end", maxFakeRequests)
	case f.fail != nil:
		return nil, f.fail
	case f.denied[bucket], f.deniedPrefixes[bucket+"/"+prefix],
		slices.ContainsFunc(f.deniedUnder, func(d string) bool { return strings.HasPrefix(bucket+"/"+prefix, d) }):
		return nil, &smithy.GenericAPIError{Code: "AccessDenied", Message: "Access Denied"}
	case f.missing[bucket]:
		return nil, &s3types.NoSuchBucket{Message: aws.String("The specified bucket does not exist")}
	}
	var keys []s3types.Object
	for _, o := range f.objects[bucket] {
		if k := aws.ToString(o.Key); strings.HasPrefix(k, prefix) && k > aws.ToString(in.ContinuationToken) {
			keys = append(keys, o)
		}
	}
	slices.SortFunc(keys, func(a, b s3types.Object) int { return strings.Compare(aws.ToString(a.Key), aws.ToString(b.Key)) })
	out := &s3.ListObjectsV2Output{}
	if n := max(f.pageSize, 1); len(keys) > n {
		keys = keys[:n]
		out.IsTruncated, out.NextContinuationToken = aws.Bool(true), keys[n-1].Key
		switch f.pages {
		case "no-token":
			out.NextContinuationToken = nil
		case "same-token":
			if in.ContinuationToken != nil {
				out.NextContinuationToken, out.Contents = in.ContinuationToken, nil
				return out, nil
			}
		case "cycle":
			if f.first == nil {
				f.first = out.NextContinuationToken
			} else if aws.ToString(in.ContinuationToken) != aws.ToString(f.first) {
				out.NextContinuationToken = f.first
			}
		case "unflagged":
			out.IsTruncated = nil
		}
	}
	out.Contents = keys
	return out, nil
}

func (f *fakeBuckets) GetObject(_ context.Context, in *s3.GetObjectInput, _ ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	bucket, key := aws.ToString(in.Bucket), aws.ToString(in.Key)
	f.got = append(f.got, key)
	body, ok := f.bodies[bucket][key]
	if !ok {
		return nil, &s3types.NoSuchKey{Message: aws.String("The specified key does not exist.")}
	}
	return &s3.GetObjectOutput{Body: io.NopCloser(bytes.NewReader(body)), ContentLength: aws.Int64(int64(len(body)))}, nil
}

// HeadObject answers for an object f.objects holds, as stored under the KMS
// key kms gives it, and NotFound for any other: the guard's HEADs of a
// manifest and its data (#2656).
func (f *fakeBuckets) HeadObject(_ context.Context, in *s3.HeadObjectInput, _ ...func(*s3.Options)) (*s3.HeadObjectOutput, error) {
	bucket, key := aws.ToString(in.Bucket), aws.ToString(in.Key)
	for _, o := range f.objects[bucket] {
		if aws.ToString(o.Key) != key {
			continue
		}
		out := &s3.HeadObjectOutput{ContentLength: o.Size, LastModified: o.LastModified,
			StorageClass: s3types.StorageClass(o.StorageClass)}
		if k := f.kms[bucket+"/"+key]; k != "" {
			out.ServerSideEncryption, out.SSEKMSKeyId = s3types.ServerSideEncryptionAwsKms, aws.String(k)
		}
		return out, nil
	}
	return nil, &smithy.GenericAPIError{Code: "NotFound", Message: "Not Found"}
}

// put stores key in bucket, size bytes in class, modified at at.
func (f *fakeBuckets) put(bucket, key string, size int64, class s3types.ObjectStorageClass, at time.Time) {
	if f.objects == nil {
		f.objects = map[string][]s3types.Object{}
	}
	f.objects[bucket] = append(f.objects[bucket], s3types.Object{Key: aws.String(key), Size: aws.Int64(size), StorageClass: class, LastModified: aws.Time(at)})
}

// lister is f as a reconcileLister, in us-east-1.
func (f *fakeBuckets) lister() reconcileLister {
	return func(context.Context, string) (reconcileClient, func() string, error) {
		return f, func() string { return "us-east-1" }, nil
	}
}

// reconcileStore is a local budget store of t's own, with the Price List
// unreachable, so every price is the table's.
func reconcileStore(t *testing.T) string {
	t.Helper()
	t.Setenv("AWS_ENDPOINT_URL_PRICING", "http://127.0.0.1:1")
	_, sibling := windowStore(t)
	return sibling
}

// recordUpload records an upload of size bytes in objects objects of class
// for project, measured, as `upload` does.
func recordUpload(t *testing.T, project, uploadID string, class cargoconfig.StorageClass, size, objects int64) {
	t.Helper()
	mgr, err := loadCostManager(context.Background())
	require.NoError(t, err)
	require.NoError(t, mgr.RecordCompletedUploadByClass(context.Background(), uploadID,
		[]cost.ClassUsage{{StorageClass: class, SizeBytes: size, StoredBytes: size, Objects: objects}}, "us-east-1", uploadID, project, nil))
}

// reconcileRun runs `budget reconcile` with o (min-age 0 unless set),
// listing f, and returns its output.
func reconcileRun(t *testing.T, f *fakeBuckets, o reconcileOptions) (string, error) {
	t.Helper()
	var out bytes.Buffer
	err := runBudgetReconcile(context.Background(), &out, "", o, f.lister())
	return out.String(), err
}

// accrualEntryOf is the accrual entry of uploadID as a fresh load reads it.
func accrualEntryOf(t *testing.T, uploadID string) []cost.AccrualEntry {
	t.Helper()
	mgr, err := loadCostManager(context.Background())
	require.NoError(t, err)
	var out []cost.AccrualEntry
	for _, e := range mgr.AccrualLedger().Entries {
		if e.UploadID == uploadID {
			out = append(out, e)
		}
	}
	return out
}

// withoutSmall is listed with each upload's Small (#2275) left out, for a
// test of the rest of what a listing counts, once it has checked that
// Small counted each class's data as Data does. The #2275 tests pin what
// it counts of small objects.
func withoutSmall(t *testing.T, listed map[string]cost.ListedUpload) map[string]cost.ListedUpload {
	t.Helper()
	out := make(map[string]cost.ListedUpload, len(listed))
	for id, u := range listed {
		for class, m := range u.Data {
			s := u.Small[class]
			assert.Equal(t, []int64{m.Objects, m.Bytes}, []int64{s.Objects, s.Bytes}, "upload %q's %s: Small counts its data", id, class)
		}
		assert.Len(t, u.Small, len(u.Data), "upload %q: Small counts no other class", id)
		u.Small = nil
		out[id] = u
	}
	return out
}

// fileBytes is the file at path, or nil when there is none.
func fileBytes(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path) //nolint:gosec // test-owned temp path
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	require.NoError(t, err)
	return data
}

// storeUpload stores uploadID under s3://b/p: two chunks of half of size
// each in class, and its manifest.
func storeUpload(f *fakeBuckets, uploadID string, size int64, class s3types.ObjectStorageClass) {
	at := time.Now().Add(-time.Hour)
	f.put("b", "p/uploads/"+uploadID+"/shard-0/chunk-0.tar.zst", size/2, class, at)
	f.put("b", "p/uploads/"+uploadID+"/shard-1/chunk-1.tar.zst", size-size/2, class, at)
	f.put("b", "p/uploads/"+uploadID+"/manifest.json.gz", 300, s3types.ObjectStorageClassStandard, at)
}

// TestBudgetReconcile_OutOfBandDelete: an upload recorded with no location
// is found under --location and given it; once its objects are deleted
// outside CargoShip, a reconcile closes it; a second run changes nothing.
// Each run is a dry run until --apply, and writes nothing (#1477).
func TestBudgetReconcile_OutOfBandDelete(t *testing.T) {
	sibling := reconcileStore(t)
	recordUpload(t, "p", "up-1", cargoconfig.StorageClassStandard, 1000, 2)
	f := &fakeBuckets{pageSize: 1}
	storeUpload(f, "up-1", 1000, s3types.ObjectStorageClassStandard)

	before := fileBytes(t, sibling)
	out, err := reconcileRun(t, f, reconcileOptions{project: "p", locations: []string{"s3://b/p/"}})
	require.NoError(t, err, out)
	assert.Contains(t, out, "Dry run: nothing is written")
	assert.Contains(t, out, "located")
	assert.Equal(t, before, fileBytes(t, sibling), "a dry run writes nothing")
	assert.Equal(t, []string{"b/p/uploads/", "b/p/uploads/", "b/p/uploads/", "b/p//uploads/"}, f.listed,
		"both roots, a page at a time")

	out, err = reconcileRun(t, f, reconcileOptions{project: "p", locations: []string{"s3://b/p"}, apply: true})
	require.NoError(t, err, out)
	assert.Contains(t, out, "Written to the accrual ledger: closes 0, corrections 0, entries opened 0, locations given 1, re-pricings 0.")
	entries := accrualEntryOf(t, "up-1")
	require.Len(t, entries, 1)
	assert.Equal(t, "s3://b/p", entries[0].Location)
	assert.Empty(t, entries[0].Closes)

	f.objects = nil // deleted outside CargoShip
	out, err = reconcileRun(t, f, reconcileOptions{project: "p"})
	require.NoError(t, err, out)
	assert.Contains(t, out, "gone")
	assert.Contains(t, out, "counted to the snapshot, which errs high")
	assert.Empty(t, accrualEntryOf(t, "up-1")[0].Closes, "a dry run writes nothing")

	out, err = reconcileRun(t, f, reconcileOptions{project: "p", apply: true})
	require.NoError(t, err, out)
	assert.Contains(t, out, "Written to the accrual ledger: closes 1,")
	e := accrualEntryOf(t, "up-1")[0]
	_, closed := e.ClosedAt()
	assert.True(t, closed)
	require.Len(t, e.Closes, 1)
	assert.Equal(t, cost.CloseReconcile, e.Closes[0].Reason)

	written := fileBytes(t, sibling)
	out, err = reconcileRun(t, f, reconcileOptions{project: "p", apply: true})
	require.NoError(t, err, out)
	assert.Contains(t, out, "Nothing to change, so nothing was written.")
	assert.Equal(t, written, fileBytes(t, sibling), "a second run writes nothing")
}

// TestBudgetReconcile_ClassTransition: an upload a lifecycle rule moved to
// another class closes its entry in the old class and opens one in the new,
// priced from the dated table when the Price List doesn't answer, which the
// output says.
func TestBudgetReconcile_ClassTransition(t *testing.T) {
	reconcileStore(t)
	recordUpload(t, "p", "up-1", cargoconfig.StorageClassStandardIA, 1000, 2)
	f := &fakeBuckets{pageSize: 1000}
	storeUpload(f, "up-1", 1000, s3types.ObjectStorageClassStandardIa)
	out, err := reconcileRun(t, f, reconcileOptions{project: "p", locations: []string{"s3://b/p"}, apply: true})
	require.NoError(t, err, out)

	f.objects = nil
	storeUpload(f, "up-1", 1000, s3types.ObjectStorageClassGlacier)
	out, err = reconcileRun(t, f, reconcileOptions{project: "p", apply: true, jsonOutput: true})
	require.NoError(t, err, out)
	var rep cost.ReconcileReport
	require.NoError(t, json.Unmarshal([]byte(out), &rep), out)
	var codes []cost.ReconcileCode
	for _, c := range rep.Changes {
		codes = append(codes, c.Code)
	}
	assert.Equal(t, []cost.ReconcileCode{cost.ReconcileClassClosed, cost.ReconcileClassOpened}, codes)
	assert.True(t, rep.Written)
	assert.NotZero(t, rep.Changes[0].EarlyDeletion.ListCost, "STANDARD_IA's 30 days hadn't run")

	entries := accrualEntryOf(t, "up-1")
	require.Len(t, entries, 2)
	byClass := map[cargoconfig.StorageClass]cost.AccrualEntry{}
	for _, e := range entries {
		byClass[e.Class] = e
	}
	ia := byClass[cargoconfig.StorageClassStandardIA]
	_, closed := ia.ClosedAt()
	assert.True(t, closed)
	g := byClass[cargoconfig.StorageClassGlacier]
	assert.Equal(t, cost.AccrualReconciled, g.Origin)
	assert.Equal(t, int64(1000), g.StoredBytes)
	assert.Equal(t, int64(2), g.Objects)
	assert.Equal(t, cost.RateTable, g.Rate.Source)

	out, err = reconcileRun(t, f, reconcileOptions{project: "p"})
	require.NoError(t, err, out)
	assert.Contains(t, out, "Unchanged: 1 entries agree with the listing")
	assert.Contains(t, out, "Nothing to change in the accrual ledger.")
	assert.Contains(t, out, "--apply records the listing of 1 locations beside the accrual ledger", "#2029")
}

// TestBudgetReconcile_ClassTransitionSaysItsPriceIsTheTables: the text
// output warns of an entry it priced from the fallback table, with its date.
func TestBudgetReconcile_ClassTransitionSaysItsPriceIsTheTables(t *testing.T) {
	reconcileStore(t)
	recordUpload(t, "p", "up-1", cargoconfig.StorageClassStandard, 1000, 2)
	f := &fakeBuckets{pageSize: 1000}
	storeUpload(f, "up-1", 1000, s3types.ObjectStorageClassGlacier)
	out, err := reconcileRun(t, f, reconcileOptions{project: "p", locations: []string{"s3://b/p"}})
	require.NoError(t, err, out)
	assert.Contains(t, out, "class_opened")
	assert.Contains(t, out, "priced from CargoShip's fallback table, verified on")
}

// TestBudgetReconcile_MissingBucket: S3 answering NoSuchBucket closes
// nothing on its own (a wrong endpoint answers it too): the entries are
// shown under their bucket, left open, and the command fails, until
// --bucket-gone names the bucket.
func TestBudgetReconcile_MissingBucket(t *testing.T) {
	reconcileStore(t)
	recordUpload(t, "p", "up-1", cargoconfig.StorageClassStandard, 1000, 2)
	f := &fakeBuckets{pageSize: 1000}
	storeUpload(f, "up-1", 1000, s3types.ObjectStorageClassStandard)
	out, err := reconcileRun(t, f, reconcileOptions{project: "p", locations: []string{"s3://b/p"}, apply: true})
	require.NoError(t, err, out)

	f.missing = map[string]bool{"b": true}
	out, err = reconcileRun(t, f, reconcileOptions{project: "p", apply: true})
	require.Error(t, err)
	assert.NotErrorIs(t, err, ErrUsage)
	assert.Contains(t, err.Error(), `1 entries in buckets S3 says don't exist ("b") were left open`)
	assert.Contains(t, out, "Bucket not found")
	assert.Contains(t, out, `bucket "b": 1 entries left open`)
	assert.Empty(t, accrualEntryOf(t, "up-1")[0].Closes)

	out, err = reconcileRun(t, f, reconcileOptions{project: "p", apply: true, jsonOutput: true})
	require.Error(t, err)
	var rep cost.ReconcileReport
	require.NoError(t, json.Unmarshal([]byte(out), &rep), out)
	require.Len(t, rep.Skipped, 1)
	assert.Equal(t, cost.ReconcileBucketNotFound, rep.Skipped[0].Code)
	assert.Equal(t, 1, rep.Unreconciled)

	out, err = reconcileRun(t, f, reconcileOptions{project: "p", apply: true, bucketsGone: []string{"b"}})
	require.NoError(t, err, out)
	assert.Contains(t, out, "bucket_gone")
	_, closed := accrualEntryOf(t, "up-1")[0].ClosedAt()
	assert.True(t, closed)
}

// TestBudgetReconcile_MissingPrefix: a location whose prefix holds nothing
// any more closes every entry recorded there.
func TestBudgetReconcile_MissingPrefix(t *testing.T) {
	reconcileStore(t)
	recordUpload(t, "p", "up-1", cargoconfig.StorageClassStandard, 1000, 2)
	recordUpload(t, "p", "up-2", cargoconfig.StorageClassStandard, 1000, 2)
	f := &fakeBuckets{pageSize: 1000}
	storeUpload(f, "up-1", 1000, s3types.ObjectStorageClassStandard)
	storeUpload(f, "up-2", 1000, s3types.ObjectStorageClassStandard)
	f.put("b", "other/uploads/up-9/shard-0/chunk-0.tar.zst", 5, s3types.ObjectStorageClassStandard, time.Now())
	out, err := reconcileRun(t, f, reconcileOptions{project: "p", locations: []string{"s3://b/p"}, apply: true})
	require.NoError(t, err, out)

	f.objects = map[string][]s3types.Object{"b": f.objects["b"][len(f.objects["b"])-1:]} // only another prefix's object is left
	out, err = reconcileRun(t, f, reconcileOptions{apply: true})
	require.NoError(t, err, out)
	assert.Contains(t, out, `"s3://b/p": 0 uploads`)
	assert.Contains(t, out, "closes 2,")
	for _, id := range []string{"up-1", "up-2"} {
		_, closed := accrualEntryOf(t, id)[0].ClosedAt()
		assert.True(t, closed, id)
	}
}

// TestBudgetReconcile_ListingFailureChangesNothing: a listing that fails for
// any reason but a missing bucket stops the reconcile before anything is
// planned or written.
func TestBudgetReconcile_ListingFailureChangesNothing(t *testing.T) {
	sibling := reconcileStore(t)
	recordUpload(t, "p", "up-1", cargoconfig.StorageClassStandard, 1000, 2)
	before := fileBytes(t, sibling)
	f := &fakeBuckets{fail: &smithy.GenericAPIError{Code: "AccessDenied", Message: "Access Denied"}}
	out, err := reconcileRun(t, f, reconcileOptions{project: "p", locations: []string{"s3://b/p"}, apply: true})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "AccessDenied")
	assert.Contains(t, err.Error(), "nothing was changed")
	assert.Empty(t, out)
	assert.Equal(t, before, fileBytes(t, sibling))
}

// TestBudgetReconcile_Adopt: --adopt opens data under a location that
// nothing recorded, in the project named, which it needs.
func TestBudgetReconcile_Adopt(t *testing.T) {
	reconcileStore(t)
	f := &fakeBuckets{pageSize: 1000}
	storeUpload(f, "up-x", 1000, s3types.ObjectStorageClassStandard)

	out, err := reconcileRun(t, f, reconcileOptions{locations: []string{"s3://b/p"}})
	require.NoError(t, err, out)
	assert.Contains(t, out, "Untracked")
	assert.Contains(t, out, `"up-x" under "s3://b/p"`)

	_, err = reconcileRun(t, f, reconcileOptions{locations: []string{"s3://b/p"}, adopt: true})
	assert.ErrorIs(t, err, ErrUsage)

	out, err = reconcileRun(t, f, reconcileOptions{project: "p", locations: []string{"s3://b/p"}, adopt: true, apply: true})
	require.NoError(t, err, out)
	entries := accrualEntryOf(t, "up-x")
	require.Len(t, entries, 1)
	assert.Equal(t, "p", entries[0].Project)
	assert.Equal(t, cost.AccrualReconciled, entries[0].Origin)
	assert.Equal(t, int64(1000), entries[0].StoredBytes)
}

// TestBudgetReconcile_QuotesWhatItNames: a location, bucket or upload ID can
// hold a character that isn't a control character (Cc) but changes how a
// line reads: a bidi override, a line separator, a zero-width or soft
// hyphen, a byte-order mark, a no-break space. The output quotes each, so
// none is written raw (#1477, the #1867 review).
func TestBudgetReconcile_QuotesWhatItNames(t *testing.T) {
	for _, r := range []string{"\u202e", "\u2028", "\u200b", "\u00ad", "\ufeff", "\u00a0"} {
		t.Run(strconv.QuoteToASCII(r), func(t *testing.T) {
			reconcileStore(t)
			bucket, prefix, upload := "b"+r, "p"+r, "up"+r
			loc := "s3://" + bucket + "/" + prefix
			recordUpload(t, "p", "up-1", cargoconfig.StorageClassStandard, 1000, 2)
			recordUpload(t, "p", "up-2", cargoconfig.StorageClassStandard, 1000, 2)
			f := &fakeBuckets{pageSize: 1000}
			at := time.Now().Add(-time.Hour)
			f.put(bucket, prefix+"/uploads/up-1/shard-0/chunk-0.tar.zst", 1000, s3types.ObjectStorageClassStandard, at)
			f.put(bucket, prefix+"/uploads/"+upload+"/shard-0/chunk-0.tar.zst", 10, s3types.ObjectStorageClassStandard, at)
			// A class S3 lists is printed as listed, for one CargoShip doesn't
			// model (#1903 N3).
			f.put(bucket, prefix+"/uploads/up-2/shard-0/chunk-0.tar.zst", 1000, s3types.ObjectStorageClass("STANDARD"+r), at)
			found, err := reconcileRun(t, f, reconcileOptions{project: "p", locations: []string{loc}, apply: true})
			require.NoError(t, err, found)
			assert.Contains(t, found, "located")
			assert.Contains(t, found, "no_final_manifest", "the upload with no final manifest, as --adopt would report it (#1979 review, round 5)")
			assert.Contains(t, found, "class_opened")

			f.missing = map[string]bool{bucket: true}
			missing, err := reconcileRun(t, f, reconcileOptions{})
			require.Error(t, err)
			assert.Contains(t, missing, "Bucket not found")
			for _, text := range []string{found, missing, err.Error()} {
				assert.NotContains(t, text, r, "written raw")
			}
		})
	}
}

// TestBudgetReconcile_DirectUploadWithoutFiles: a direct upload from
// v0.31.0 to v0.43.x stored its files at uploads/<id>/<path>, and only some
// of them under a directory named files/. All of them are its data, so it
// is measured as stored, not resized to the part under files/ (#1892 review,
// I2).
func TestBudgetReconcile_DirectUploadWithoutFiles(t *testing.T) {
	reconcileStore(t)
	recordUpload(t, "p", "up-d", cargoconfig.StorageClassStandard, 1000, 3)
	f := &fakeBuckets{pageSize: 1000}
	at := time.Now().Add(-time.Hour)
	f.put("b", "p/uploads/up-d/files/x.txt", 100, s3types.ObjectStorageClassStandard, at)
	f.put("b", "p/uploads/up-d/docs/y.txt", 400, s3types.ObjectStorageClassStandard, at)
	f.put("b", "p/uploads/up-d/z.txt", 500, s3types.ObjectStorageClassStandard, at)
	f.put("b", "p/uploads/up-d/manifest.json.gz", 300, s3types.ObjectStorageClassStandard, at)
	out, err := reconcileRun(t, f, reconcileOptions{project: "p", locations: []string{"s3://b/p"}, apply: true})
	require.NoError(t, err, out)
	assert.Contains(t, out, "Unchanged: 1 entries agree with the listing")
	assert.NotContains(t, out, "resized")
	entries := accrualEntryOf(t, "up-d")
	require.Len(t, entries, 1)
	assert.Empty(t, entries[0].Closes, "nothing deleted, nothing corrected")
}

// TestBudgetReconcile_CountsTheEntriesNotRepricedByReason (#1883): with the
// Price List down, every unchanged entry is one not re-priced, so the text
// counts them under each reason, the most first, and names no entry;
// --verbose lists each, and --json gives them all.
func TestBudgetReconcile_CountsTheEntriesNotRepricedByReason(t *testing.T) {
	reconcileStore(t)
	f := &fakeBuckets{pageSize: 1000}
	for id, class := range map[string]cargoconfig.StorageClass{
		"up-1": cargoconfig.StorageClassGlacierIR, "up-2": cargoconfig.StorageClassGlacierIR, "up-3": cargoconfig.StorageClassStandard,
	} {
		recordUpload(t, "p", id, class, 1000, 2)
		storeUpload(f, id, 1000, s3types.ObjectStorageClass(class))
	}
	_, err := reconcileRun(t, f, reconcileOptions{project: "p", locations: []string{"s3://b/p"}, apply: true})
	require.NoError(t, err)

	out, err := reconcileRun(t, f, reconcileOptions{project: "p"})
	require.NoError(t, err, out)
	gir := "fallback_price 2 entries: the AWS Price List didn't answer for GLACIER_IR in us-east-1"
	std := "fallback_price 1 entry: the AWS Price List didn't answer for STANDARD in us-east-1"
	assert.Contains(t, out, "Not re-priced: 3 entries keep their rate")
	require.Contains(t, out, gir)
	require.Contains(t, out, std)
	assert.Less(t, strings.Index(out, gir), strings.Index(out, std), "the most first")
	assert.Contains(t, out, "--verbose lists each entry; --json gives them all")
	for _, id := range []string{"up-1", "up-2", "up-3"} {
		assert.NotContains(t, out, strconv.Quote(id), "no entry is named")
	}

	out, err = reconcileRun(t, f, reconcileOptions{project: "p", verbose: true})
	require.NoError(t, err, out)
	for _, id := range []string{"up-1", "up-2", "up-3"} {
		assert.Contains(t, out, "fallback_price "+strconv.Quote(id)+` (project "p", `, "--verbose names each")
	}
	assert.NotContains(t, out, "entries: the AWS Price List")
	assert.NotContains(t, out, "entry: the AWS Price List")

	out, err = reconcileRun(t, f, reconcileOptions{project: "p", jsonOutput: true})
	require.NoError(t, err, out)
	var rep cost.ReconcileReport
	require.NoError(t, json.Unmarshal([]byte(out), &rep), out)
	assert.Len(t, rep.NotRepriced, 3)
}

// TestBudgetReconcile_RepricesToAnOverrideNeverTheTable (#1883): an entry
// whose data didn't change keeps its rate, and is counted as not re-priced
// under the reason, while only the fallback table could price it. Once a
// price override applies, the dry run shows the re-pricing, --apply writes
// it, from the snapshot on, and the next run changes nothing.
func TestBudgetReconcile_RepricesToAnOverrideNeverTheTable(t *testing.T) {
	reconcileStore(t)
	recordUpload(t, "p", "up-1", cargoconfig.StorageClassGlacierIR, 1000, 2)
	f := &fakeBuckets{pageSize: 1000}
	storeUpload(f, "up-1", 1000, s3types.ObjectStorageClassGlacierIr)
	out, err := reconcileRun(t, f, reconcileOptions{project: "p", locations: []string{"s3://b/p"}, apply: true})
	require.NoError(t, err, out)
	assert.Contains(t, out, "Not re-priced: 1 entry keeps its rate")
	assert.Contains(t, out, "fallback_price 1 entry: the AWS Price List didn't answer for GLACIER_IR in us-east-1")
	assert.Contains(t, out, "re-pricings 0.")
	before := accrualEntryOf(t, "up-1")
	require.Len(t, before, 1)
	assert.Empty(t, before[0].Repricings)
	assert.Equal(t, cost.RateTable, before[0].Rate.Source)

	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	require.NoError(t, os.WriteFile(filepath.Join(home, ".cargoship.yaml"),
		[]byte("cost_control:\n  pricing:\n    price_overrides:\n      GLACIER_IR:\n        storage_per_gb_month: 0.003\n"), 0o600))
	out, err = reconcileRun(t, f, reconcileOptions{project: "p"})
	require.NoError(t, err, out)
	assert.Contains(t, out, `repriced      "up-1" (project "p", "GLACIER_IR", entry `)
	assert.Contains(t, out, "$0.004 list / $0.004 net per GB-month, now $0.004 list / $0.003 net (custom)")
	assert.Contains(t, out, "(a price override prices it now; it accrues at it from the snapshot on)")
	assert.Contains(t, out, "Nothing written (dry run). --apply writes closes 0, corrections 0, entries opened 0, locations given 0, re-pricings 1.")
	assert.NotContains(t, out, "Not re-priced")
	assert.Empty(t, accrualEntryOf(t, "up-1")[0].Repricings, "a dry run writes nothing")

	out, err = reconcileRun(t, f, reconcileOptions{project: "p", apply: true, jsonOutput: true})
	require.NoError(t, err, out)
	var rep cost.ReconcileReport
	require.NoError(t, json.Unmarshal([]byte(out), &rep), out)
	require.Len(t, rep.Changes, 1)
	c := rep.Changes[0]
	assert.Equal(t, cost.ReconcileRepriced, c.Code)
	require.NotNil(t, c.FromRate)
	require.NotNil(t, c.Rate)
	assert.Equal(t, cost.RateTable, c.FromRate.Source)
	assert.Equal(t, cost.RateCustom, c.Rate.Source)
	assert.InDelta(t, 0.003, c.Rate.Net, 1e-12)
	assert.Equal(t, c.FromRate.List, c.Rate.List, "the list price in force stays beside the override")
	assert.True(t, rep.Written)
	after := accrualEntryOf(t, "up-1")
	require.Len(t, after, 1)
	require.Len(t, after[0].Repricings, 1)
	r := after[0].Repricings[0]
	assert.Equal(t, c.RepricingID, r.ID)
	assert.Equal(t, rep.At, r.At, "from the snapshot on")
	assert.Equal(t, before[0].Start, after[0].Start, "its minimum still counts from its start")
	assert.Equal(t, before[0].Rate, after[0].Rate, "its past keeps the rate it accrued at")

	out, err = reconcileRun(t, f, reconcileOptions{project: "p", apply: true})
	require.NoError(t, err, out)
	assert.Contains(t, out, "Nothing to change in the accrual ledger, so nothing was written to it.")
	assert.Contains(t, out, "Recorded the listing of 1 locations beside the accrual ledger", "#2029")
	assert.Len(t, accrualEntryOf(t, "up-1")[0].Repricings, 1)
}

// TestListReconcileLocation_RefusesABrokenPagination: a truncated page with
// no token to go on, or with a token it was already asked for (the last, or
// an earlier one), or a page with a token to go on that isn't marked
// truncated, would end the listing early or never, and a listing cut short
// would close what it didn't reach as gone. It is a listing error, and
// nothing is changed.
func TestListReconcileLocation_RefusesABrokenPagination(t *testing.T) {
	for pages, says := range map[string]string{
		"no-token":   "a truncated page with no token to go on",
		"same-token": "a truncated page with a token it was already asked for",
		"cycle":      "a truncated page with a token it was already asked for",
		"unflagged":  "a page not marked truncated with a token to go on",
	} {
		t.Run(pages, func(t *testing.T) {
			sibling := reconcileStore(t)
			recordUpload(t, "p", "up-1", cargoconfig.StorageClassStandard, 1000, 2)
			recordUpload(t, "p", "up-2", cargoconfig.StorageClassStandard, 1000, 2)
			f := &fakeBuckets{pageSize: 1}
			storeUpload(f, "up-1", 1000, s3types.ObjectStorageClassStandard)
			storeUpload(f, "up-2", 1000, s3types.ObjectStorageClassStandard)
			_, _, err := listReconcileLocation(context.Background(), f, "b", "p", nil)
			require.NoError(t, err, "paginated as S3 does, it lists everything")

			before := fileBytes(t, sibling)
			f.pages = pages
			_, _, err = listReconcileLocation(context.Background(), f, "b", "p", nil)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "S3 answered "+says)
			out, err := reconcileRun(t, f, reconcileOptions{project: "p", locations: []string{"s3://b/p"}, apply: true})
			require.Error(t, err)
			assert.Contains(t, err.Error(), "nothing was changed")
			assert.Empty(t, out)
			assert.Equal(t, before, fileBytes(t, sibling))
		})
	}
}

// TestBudgetReconcile_Usage: what the command refuses before it reads the
// store.
func TestBudgetReconcile_Usage(t *testing.T) {
	reconcileStore(t)
	for name, o := range map[string]reconcileOptions{
		"--adopt with no project":  {adopt: true},
		"a location that isn't s3": {locations: []string{"b/p"}},
		"a negative --min-age":     {minAge: -time.Minute},
		"a --bucket-gone URL":      {bucketsGone: []string{"s3://b"}},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := reconcileRun(t, &fakeBuckets{}, o)
			assert.ErrorIs(t, err, ErrUsage)
		})
	}
}

// TestListReconcileLocation: the listing sums each upload's data objects by
// class, under both roots, and tells its final manifest from the rest; an
// object with no class is STANDARD. It gives the latest LastModified of an
// upload's objects, and the earliest and latest of its data objects alone,
// which date a move (#1979 review, round 2).
func TestListReconcileLocation(t *testing.T) {
	at := time.Date(2027, 1, 2, 3, 4, 5, 0, time.UTC)
	f := &fakeBuckets{pageSize: 2}
	f.put("b", "p/uploads/u1/shard-0/chunk-0.tar.zst", 10, "", at.Add(30*time.Minute))
	f.put("b", "p/uploads/u1/shard-1/chunk-1.tar.zst", 20, s3types.ObjectStorageClassGlacier, at.Add(time.Hour))
	f.put("b", "p/uploads/u1/manifest.encrypted.json.gz", 1, s3types.ObjectStorageClassStandard, at.Add(-time.Hour))
	f.put("b", "p//uploads/u1/shard-2/chunk-2.tar.zst", 30, s3types.ObjectStorageClassGlacier, at)
	f.put("b", "p/uploads/u2/files/a/b.txt", 5, s3types.ObjectStorageClassStandard, at)
	f.put("b", "p/uploads/u2/manifest.partial.json.gz", 1, s3types.ObjectStorageClassStandard, at)
	f.put("b", "p/uploads/stray", 1, s3types.ObjectStorageClassStandard, at)
	f.put("b", "q/uploads/u3/shard-0/chunk-0.tar.zst", 1, s3types.ObjectStorageClassStandard, at)
	// A direct upload from v0.31.0 to v0.43.x stored its files at
	// uploads/<id>/<path>, without files/ (#1020 came in v0.44.0).
	f.put("b", "p/uploads/u4/files/x.txt", 100, s3types.ObjectStorageClassStandard, at)
	f.put("b", "p/uploads/u4/docs/y.txt", 400, s3types.ObjectStorageClassStandard, at)
	f.put("b", "p/uploads/u4/z.txt", 500, s3types.ObjectStorageClassStandard, at)
	f.put("b", "p/uploads/u4/docs/manifest.json.gz", 7, s3types.ObjectStorageClassStandard, at)
	f.put("b", "p/uploads/u4/docs/manifest.partial.json.gz", 3, s3types.ObjectStorageClassStandard, at)
	f.put("b", "p/uploads/u4/docs/manifest.json.gz.pre-compact.bak", 11, s3types.ObjectStorageClassStandard, at)
	f.put("b", "p/uploads/u4/manifest.json.gz", 1, s3types.ObjectStorageClassStandard, at.Add(2*time.Hour))
	f.put("b", "p/uploads/u4/manifest.json.gz.pre-compact.bak", 1, s3types.ObjectStorageClassStandard, at)
	f.put("b", "p/uploads/u4/manifest.partial.encrypted.json.gz", 1, s3types.ObjectStorageClassStandard, at)

	got, missing, err := listReconcileLocation(context.Background(), f, "b", "p", nil)
	require.NoError(t, err)
	assert.False(t, missing)
	assert.Equal(t, map[string]cost.ListedUpload{
		"u1": {Data: map[string]cost.ListedClass{
			"STANDARD": {Bytes: 10, Objects: 1, Oldest: at.Add(30 * time.Minute), Newest: at.Add(30 * time.Minute)},
			"GLACIER":  {Bytes: 50, Objects: 2, Oldest: at, Newest: at.Add(time.Hour)},
		}, Manifest: true, Newest: at.Add(time.Hour)},
		"u2": {Data: map[string]cost.ListedClass{"STANDARD": {Bytes: 5, Objects: 1, Oldest: at, Newest: at}}, Other: 1, Newest: at},
		"u4": {Data: map[string]cost.ListedClass{"STANDARD": {Bytes: 1021, Objects: 6, Oldest: at, Newest: at}}, Manifest: true, Other: 2,
			Newest: at.Add(2 * time.Hour)},
	}, withoutSmall(t, got), "each class dated by its own data; a control object is one only at the upload's root, and dates only Newest")

	f.missing = map[string]bool{"b": true}
	got, missing, err = listReconcileLocation(context.Background(), f, "b", "p", nil)
	require.NoError(t, err)
	assert.True(t, missing)
	assert.Empty(t, got)
}
