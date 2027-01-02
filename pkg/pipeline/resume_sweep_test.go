package pipeline

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/pricingfallback"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// fakeSweep is the S3 the sweep sees (sweepAPI): one page of objects and one
// of multipart uploads, each upload's parts, and the deletes and aborts asked
// for, which it records. A DeleteObjects lists each key it deleted unless the
// request is quiet, as S3 does; with empty, it answers with nothing and
// deletes nothing (#2015's shape). A HEAD finds a key of objects it didn't
// delete stored, and any other key not found.
type fakeSweep struct {
	objects    []types.Object
	listErr    error
	uploads    []types.MultipartUpload
	uploadsErr error
	parts      map[string][]types.Part // by upload ID
	partsErr   map[string]error
	deleteErr  error
	refuse     map[string]string // key → the code DeleteObjects lists it under Errors with
	abortErr   map[string]error  // by upload ID
	empty      bool

	deleted, aborted []string
	calls            []string // each call's name, in order

	// headMu guards calls in HeadObject, which the sweep calls from several
	// goroutines at once (#2312: headLegacy).
	headMu sync.Mutex
}

func (f *fakeSweep) HeadObject(_ context.Context, in *s3.HeadObjectInput, _ ...func(*s3.Options)) (*s3.HeadObjectOutput, error) {
	f.headMu.Lock()
	defer f.headMu.Unlock()
	f.calls = append(f.calls, "HeadObject")
	k := aws.ToString(in.Key)
	stored := slices.ContainsFunc(f.objects, func(o types.Object) bool { return aws.ToString(o.Key) == k })
	if !stored || slices.Contains(f.deleted, k) {
		return nil, &smithy.GenericAPIError{Code: "NotFound", Message: "Not Found"}
	}
	return &s3.HeadObjectOutput{}, nil
}

func (f *fakeSweep) ListObjectsV2(_ context.Context, _ *s3.ListObjectsV2Input, _ ...func(*s3.Options)) (
	*s3.ListObjectsV2Output, error) {
	f.calls = append(f.calls, "ListObjectsV2")
	if f.listErr != nil {
		return nil, f.listErr
	}
	return &s3.ListObjectsV2Output{Contents: f.objects}, nil
}

func (f *fakeSweep) ListMultipartUploads(_ context.Context, _ *s3.ListMultipartUploadsInput, _ ...func(*s3.Options)) (
	*s3.ListMultipartUploadsOutput, error) {
	f.calls = append(f.calls, "ListMultipartUploads")
	if f.uploadsErr != nil {
		return nil, f.uploadsErr
	}
	return &s3.ListMultipartUploadsOutput{Uploads: f.uploads}, nil
}

func (f *fakeSweep) ListParts(_ context.Context, in *s3.ListPartsInput, _ ...func(*s3.Options)) (*s3.ListPartsOutput, error) {
	f.calls = append(f.calls, "ListParts")
	if err := f.partsErr[aws.ToString(in.UploadId)]; err != nil {
		return nil, err
	}
	return &s3.ListPartsOutput{Parts: f.parts[aws.ToString(in.UploadId)]}, nil
}

func (f *fakeSweep) DeleteObjects(_ context.Context, in *s3.DeleteObjectsInput, _ ...func(*s3.Options)) (
	*s3.DeleteObjectsOutput, error) {
	f.calls = append(f.calls, "DeleteObjects")
	if f.deleteErr != nil {
		return nil, f.deleteErr
	}
	out := &s3.DeleteObjectsOutput{}
	if f.empty {
		return out, nil
	}
	for _, o := range in.Delete.Objects {
		k := aws.ToString(o.Key)
		if code, ok := f.refuse[k]; ok {
			out.Errors = append(out.Errors, types.Error{Key: o.Key, Code: aws.String(code), Message: aws.String("refused")})
			continue
		}
		f.deleted = append(f.deleted, k)
		if !aws.ToBool(in.Delete.Quiet) {
			out.Deleted = append(out.Deleted, types.DeletedObject{Key: o.Key})
		}
	}
	return out, nil
}

func (f *fakeSweep) AbortMultipartUpload(_ context.Context, in *s3.AbortMultipartUploadInput, _ ...func(*s3.Options)) (
	*s3.AbortMultipartUploadOutput, error) {
	f.calls = append(f.calls, "AbortMultipartUpload")
	if err := f.abortErr[aws.ToString(in.UploadId)]; err != nil {
		return nil, err
	}
	f.aborted = append(f.aborted, aws.ToString(in.UploadId))
	return &s3.AbortMultipartUploadOutput{}, nil
}

// sweepPipeline is a resumed run of upload u under prefix p that started at
// started.
func sweepPipeline(started time.Time) *Pipeline {
	return &Pipeline{config: &PipelineConfig{S3Bucket: "b", S3Prefix: "p", UploadID: "u", ResumeUploadID: "u",
		UseRealS3: true, Quiet: true}, runStarted: started}
}

func object(key string, size int64, at time.Time) types.Object {
	return types.Object{Key: aws.String(key), Size: aws.Int64(size), LastModified: aws.Time(at)}
}

// glacierIR is object, listed in GLACIER_IR.
func glacierIR(key string, size int64, at time.Time) types.Object {
	o := object(key, size, at)
	o.StorageClass = types.ObjectStorageClassGlacierIr
	return o
}

// TestSweepObjects pins which objects a resume's sweep deletes (#2004): a
// data object under the upload's own uploads/<id>/ that no manifest names,
// that this run didn't send and deleteReplaced didn't handle, dated before
// the second this run started. The rest are kept. #2203: those kept for
// their date, or for having none, are said and counted in Result.Undeleted:
// they were kept with no word, and the budget didn't count them. This fake
// sends no Date, so the second is this host's.
func TestSweepObjects(t *testing.T) {
	started := time.Date(2026, 12, 7, 12, 0, 0, 500_000_000, time.UTC)
	before, after := started.Add(-time.Hour), started.Add(time.Minute)
	m := &manifest.Manifest{
		Chunks: []manifest.ChunkEntry{{S3Key: "uploads/u/shard-0/chunk-0.tar.zst"}},
		Files: []manifest.FileEntry{
			{Path: "/src/a", S3Key: "uploads/u/shard-0/chunk-0.tar.zst"},
			{Path: "/src/d", S3Key: "p/uploads/u/files/d", ObjectETag: "e", Mode: new(uint32(0o644))},
			{Path: "/src/dup", S3Key: "p/uploads/u/files/d", OriginalS3Key: "p/uploads/u/files/orig", ObjectETag: "e", Mode: new(uint32(0o644))},
		},
	}
	f := &fakeSweep{objects: []types.Object{
		object("p/uploads/u/shard-0/chunk-0.tar.zst", 10, before),                      // named
		object("p/uploads/u/files/d", 11, before),                                      // named
		object("p/uploads/u/files/orig", 12, before),                                   // a duplicate's
		object("p/uploads/u/shard-2/chunk-5.tar.zst", 13, before),                      // this run sent it
		object("p/uploads/u/shard-1/chunk-3.tar.zst", 14, before),                      // deleteReplaced's
		object("p/uploads/u/manifest.json.gz", 15, before),                             // not data
		object("p/uploads/u/shard-3/chunk-8.tar.zst", 16, after),                       // dated after the run started
		object("p/uploads/u/shard-3/chunk-9.tar.zst", 17, started),                     // in the second it started
		{Key: aws.String("p/uploads/u/shard-3/chunk-10.tar.zst"), Size: aws.Int64(18)}, // undated
		object("p/uploads/other/shard-0/chunk-1.tar.zst", 19, before),                  // another upload's
		object("p/uploads/u/shard-1/chunk-999.tar.zst", 100, before),                   // a stopped run's
		object("p/uploads/u/files/left", 200, before),                                  // a stopped run's
		glacierIR("p/uploads/u/shard-2/chunk-997.tar.zst", 400, before),                // a stopped run's
	}}
	p := sweepPipeline(started)
	p.multiPrefixUploader = &S3MultiPrefixUploaderStage{}
	p.multiPrefixUploader.noteSent("uploads/u/shard-2/chunk-5.tar.zst")
	p.replacedChunks = []manifest.ChunkEntry{{S3Key: "uploads/u/shard-1/chunk-3.tar.zst"}}

	stderr := captureStderr(t, func() { p.sweepWith(context.Background(), f, m) })
	sort.Strings(f.deleted)
	assert.Equal(t, []string{"p/uploads/u/files/left", "p/uploads/u/shard-1/chunk-999.tar.zst",
		"p/uploads/u/shard-2/chunk-997.tar.zst"}, f.deleted)
	// #2043 review M1: by class, for the budget to book their early deletion.
	assert.Equal(t, SweepTotal{Objects: 3, Bytes: 700, ByClass: map[types.StorageClass]ClassTotal{
		types.StorageClassStandard: {Objects: 2, Bytes: 300, Stored: 300}, types.StorageClassGlacierIr: {Objects: 1, Bytes: 400, Stored: 400}},
		// #2275: and of each, its size, as S3 lists it.
		SmallByClass: map[types.StorageClass]SmallTotal{
			types.StorageClassStandard:  {Sized: 2, Small: pricingfallback.SmallObjectsOf(100, 200)},
			types.StorageClassGlacierIr: {Sized: 1, Small: pricingfallback.SmallObjectsOf(400)}}}, p.swept)
	assert.Equal(t, map[types.StorageClass]ClassTotal{types.StorageClassStandard: {Objects: 3, Bytes: 51, Stored: 51}},
		p.undeleted, "chunk-8, -9 and -10 are kept for their date, and counted")
	assert.Contains(t, stderr, "⚠️  Kept 3 objects (51 B) a stopped run left under s3://b/p/uploads/u/, which no "+
		"manifest names: S3 dates them from 2026-12-07T12:00:00Z on, the second this resume started by S3's clock, or "+
		"gives them no date, so they may be a run's that started meanwhile.")
	for _, k := range []string{"chunk-8.tar.zst", "chunk-9.tar.zst", "chunk-10.tar.zst"} {
		assert.Contains(t, stderr, "s3://b/p/uploads/u/shard-3/"+k)
	}
	for _, k := range []string{"chunk-0.tar.zst", "files/d", "files/orig", "chunk-5.tar.zst", "chunk-3.tar.zst",
		"manifest.json.gz", "uploads/other/"} {
		assert.NotContains(t, stderr, k, "an object the sweep keeps for another reason isn't counted")
	}
}

// TestSweepObjects_ARefusedDeleteIsCounted: a delete S3 refuses, key by key
// or the whole request, doesn't fail the run. Each object left is said on
// stderr and counted in Result.Undeleted, in its class, so the ledger errs
// high; the others are swept.
func TestSweepObjects_ARefusedDeleteIsCounted(t *testing.T) {
	started := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	before := started.Add(-time.Hour)
	glacier := object("p/uploads/u/shard-1/chunk-998.tar.zst", 20, before)
	glacier.StorageClass = types.ObjectStorageClassGlacierIr
	objects := []types.Object{object("p/uploads/u/shard-0/chunk-999.tar.zst", 10, before), glacier}

	t.Run("key by key", func(t *testing.T) {
		f := &fakeSweep{objects: objects, refuse: map[string]string{"p/uploads/u/shard-1/chunk-998.tar.zst": "AccessDenied"}}
		p := sweepPipeline(started)
		p.multiPrefixUploader = &S3MultiPrefixUploaderStage{}
		stderr := captureStderr(t, func() { p.sweepWith(context.Background(), f, &manifest.Manifest{}) })
		assert.Contains(t, stderr, "Could not delete s3://b/p/uploads/u/shard-1/chunk-998.tar.zst, which a stopped "+
			"run stored and no manifest names: AccessDenied: refused. It may still be stored and billed until you delete "+
			"it; the budget counts it")
		assert.NotContains(t, stderr, "chunk-999")
		assert.Equal(t, SweepTotal{Objects: 1, Bytes: 10, ByClass: map[types.StorageClass]ClassTotal{
			types.StorageClassStandard: {Objects: 1, Bytes: 10, Stored: 10}}, SmallByClass: map[types.StorageClass]SmallTotal{
			types.StorageClassStandard: {Sized: 1, Small: pricingfallback.SmallObjectsOf(10)}}}, p.swept, "only what it deleted")
		assert.Equal(t, map[types.StorageClass]ClassTotal{types.StorageClassGlacierIr: {Objects: 1, Bytes: 20, Stored: 20}}, p.undeleted)
	})
	t.Run("the whole request", func(t *testing.T) {
		f := &fakeSweep{objects: objects, deleteErr: errors.New("AccessDenied: denied")}
		p := sweepPipeline(started)
		p.multiPrefixUploader = &S3MultiPrefixUploaderStage{}
		stderr := captureStderr(t, func() { p.sweepWith(context.Background(), f, &manifest.Manifest{}) })
		assert.Contains(t, stderr, "Could not delete s3://b/p/uploads/u/shard-0/chunk-999.tar.zst")
		assert.Contains(t, stderr, "Could not delete s3://b/p/uploads/u/shard-1/chunk-998.tar.zst")
		assert.Zero(t, p.swept)
		assert.Equal(t, map[types.StorageClass]ClassTotal{types.StorageClassStandard: {Objects: 1, Bytes: 10, Stored: 10},
			types.StorageClassGlacierIr: {Objects: 1, Bytes: 20, Stored: 20}}, p.undeleted)
	})
	t.Run("the listing", func(t *testing.T) {
		f := &fakeSweep{listErr: errors.New("AccessDenied: no list"), uploadsErr: errors.New("AccessDenied: no list")}
		p := sweepPipeline(started)
		stderr := captureStderr(t, func() { p.sweepWith(context.Background(), f, &manifest.Manifest{}) })
		assert.Contains(t, stderr, "Could not list s3://b/p/uploads/u/ to remove what a stopped run left there")
		assert.Contains(t, stderr, "Could not list the multipart uploads under s3://b/p/uploads/u/")
		assert.Empty(t, f.deleted)
		assert.Zero(t, p.swept)
	})
}

func mpu(key, id string, at time.Time) types.MultipartUpload {
	return types.MultipartUpload{Key: aws.String(key), UploadId: aws.String(id), Initiated: aws.Time(at)}
}

func part(size int64, at time.Time) types.Part {
	return types.Part{Size: aws.Int64(size), LastModified: aws.Time(at)}
}

// TestSweepUploads pins which multipart uploads the sweep aborts (#2004): one
// under the upload initiated before this run started and quiet for the quiet
// period. One still receiving parts is left, said and counted; one that is
// gone is passed over; one whose abort is refused is said and counted.
func TestSweepUploads(t *testing.T) {
	now := time.Now()
	started := now.Add(-time.Minute)
	old := now.Add(-time.Hour)
	f := &fakeSweep{
		uploads: []types.MultipartUpload{
			mpu("p/uploads/u/shard-0/chunk-997.tar.zst", "quiet", old),
			mpu("p/uploads/u/shard-0/chunk-996.tar.zst", "active", old),
			mpu("p/uploads/u/shard-0/chunk-995.tar.zst", "gone", old),
			mpu("p/uploads/u/shard-0/chunk-994.tar.zst", "refused", old),
			mpu("p/uploads/u/shard-0/chunk-993.tar.zst", "late", now),    // initiated after the run started
			mpu("p/uploads/other/shard-0/chunk-1.tar.zst", "other", old), // a server that ignores Prefix
			{Key: aws.String("p/uploads/u/shard-0/chunk-992.tar.zst"), UploadId: aws.String("undated")},
		},
		parts: map[string][]types.Part{
			"quiet":   {part(5, old), part(7, old.Add(time.Minute))},
			"active":  {part(9, now.Add(-time.Minute))},
			"refused": {part(11, old)},
		},
		partsErr: map[string]error{"gone": &types.NoSuchUpload{}},
		abortErr: map[string]error{"refused": errors.New("AccessDenied: no abort")},
	}
	f.parts["late"] = []types.Part{part(13, now)}
	f.parts["undated"] = []types.Part{part(17, now)}
	p := sweepPipeline(started)
	cutoff := started.Truncate(time.Second)
	stderr := captureStderr(t, func() { p.sweepUploads(context.Background(), f, []string{"p/uploads/u/"}, cutoff) })
	assert.Equal(t, []string{"quiet"}, f.aborted)
	assert.Equal(t, SweepTotal{Uploads: 1, UploadBytes: 12}, p.swept)
	assert.Contains(t, stderr, "Left the multipart upload of s3://b/p/uploads/u/shard-0/chunk-996.tar.zst: it "+
		"received a part 1m0s ago, so a run may still be storing it")
	assert.Contains(t, stderr, "Could not abort the multipart upload of s3://b/p/uploads/u/shard-0/chunk-994.tar.zst")
	// #2203: one initiated from the cutoff on, or undated, is said and counted.
	for _, k := range []string{"chunk-993", "chunk-992"} {
		assert.Contains(t, stderr, "Left the multipart upload of s3://b/p/uploads/u/shard-0/"+k+".tar.zst: S3 dates its "+
			"start from "+cutoff.UTC().Format(time.RFC3339)+" on, the second this resume started by S3's clock, or "+
			"gives it no date, so a run that started meanwhile may be storing it.")
	}
	for _, k := range []string{"chunk-995", "other", "chunk-997"} {
		assert.NotContains(t, stderr, k)
	}
	assert.Equal(t, map[types.StorageClass]ClassTotal{types.StorageClassStandard: {Bytes: 50, Stored: 50, Estimated: true}},
		p.undeleted, "the parts of the active upload, the refused one, the late one and the undated one, and no "+
			"object: an estimate, which no listing shows")
}

// TestSweepWith_SaysWhatItRemoved: the sweep says what it removed, by count
// and bytes, unless the run is quiet; it says nothing when it removed
// nothing.
func TestSweepWith_SaysWhatItRemoved(t *testing.T) {
	now := time.Now()
	old := now.Add(-time.Hour)
	f := &fakeSweep{
		objects: []types.Object{object("p/uploads/u/shard-0/chunk-999.tar.zst", 3000, old),
			object("p/uploads/u/shard-1/chunk-998.tar.zst", 2000, old)},
		uploads: []types.MultipartUpload{mpu("p/uploads/u/shard-0/chunk-997.tar.zst", "quiet", old)},
		parts:   map[string][]types.Part{"quiet": {part(24, old)}},
	}
	p := sweepPipeline(now)
	p.config.Quiet = false
	out := captureStdout2004(t, func() { p.sweepWith(context.Background(), f, &manifest.Manifest{}) })
	assert.Equal(t, "🧹 Removed 2 objects (4.9 KiB) and 1 open multipart upload (24 B of parts) that a stopped run "+
		"left under upload u, which no manifest names\n", out)

	p = sweepPipeline(now)
	p.config.Quiet = false
	assert.Empty(t, captureStdout2004(t, func() { p.sweepWith(context.Background(), &fakeSweep{}, &manifest.Manifest{}) }))
}

// TestSweepWith_AGhostshipCycleSaysWhatItLeft pins #2004's design call
// (issuecomment-7510809024). A resumed ghostship cycle's writer role is
// delete-free by design, so its sweep sends no delete, and no multipart
// listing, parts listing or abort: the bucket's lifecycle rule aborts the
// uploads. It lists the upload, and says in one line on stderr what is left
// there: the partial manifest, which the run doesn't delete either, and
// what a stopped cycle left that no manifest names, by count and bytes. It
// names the partial and the first 20 of the others, with how many more, and
// counts those others in Result.Undeleted. A listing that fails is one
// warning.
func TestSweepWith_AGhostshipCycleSaysWhatItLeft(t *testing.T) {
	started := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	before := started.Add(-time.Hour)
	partial := object("p/uploads/u/"+manifest.PartialManifestFileNameGZ, 50, started.Add(time.Minute)) // this run's
	var objects []types.Object
	named := []string{"s3://b/p/uploads/u/" + manifest.PartialManifestFileNameGZ}
	for i := 900; i < 922; i++ {
		key := fmt.Sprintf("p/uploads/u/shard-0/chunk-%d.tar.zst", i)
		objects = append(objects, object(key, 100, before))
		if i < 920 {
			named = append(named, "s3://b/"+key)
		}
	}
	objects = append(objects, partial, object("p/uploads/u/shard-0/chunk-0.tar.zst", 7, before), // the manifest's
		object("p/uploads/u/"+manifest.ManifestFileNameGZ, 60, started.Add(time.Minute)))
	m := &manifest.Manifest{Chunks: []manifest.ChunkEntry{{S3Key: "uploads/u/shard-0/chunk-0.tar.zst"}}}
	cycle := func() *Pipeline {
		p := sweepPipeline(started)
		p.config.SyncCycle, p.config.Quiet = resume.CycleGhostship, false
		p.multiPrefixUploader = &S3MultiPrefixUploaderStage{}
		return p
	}

	f := &fakeSweep{objects: objects, uploads: []types.MultipartUpload{mpu("p/uploads/u/shard-0/chunk-997.tar.zst",
		"open", before)}, parts: map[string][]types.Part{"open": {part(24, before)}}}
	p := cycle()
	var stdout string
	stderr := captureStderr(t, func() {
		stdout = captureStdout2004(t, func() { p.sweepWith(context.Background(), f, m) })
	})
	assert.Equal(t, []string{"ListObjectsV2"}, f.calls, "no delete, and no multipart call")
	assert.Equal(t, "⚠️  This writer's role can't delete, by design, what upload u leaves under s3://b/p/uploads/u/: "+
		"its partial manifest, which its final manifest supersedes, and 22 objects (2.1 KiB) a stopped cycle stored "+
		"that no manifest names, which the budget counts. They stay billed; a role with s3:DeleteObject can delete "+
		"them: "+strings.Join(named, ", ")+", and 2 more\n", stderr)
	assert.Empty(t, stdout, "nothing was removed")
	assert.Zero(t, p.swept)
	assert.Equal(t, map[types.StorageClass]ClassTotal{types.StorageClassStandard: {Objects: 22, Bytes: 2200, Stored: 2200}},
		p.undeleted, "the ledger counts the stopped cycle's objects, at the sizes S3 lists them at, not the partial manifest")

	// Only the partial manifest, as after a resume whose stopped cycle left
	// nothing else.
	f = &fakeSweep{objects: []types.Object{partial}}
	p = cycle()
	stderr = captureStderr(t, func() { p.sweepWith(context.Background(), f, m) })
	assert.Equal(t, "⚠️  This writer's role can't delete, by design, what upload u leaves under s3://b/p/uploads/u/: "+
		"its partial manifest, which its final manifest supersedes. It stays billed; a role with s3:DeleteObject can "+
		"delete it: s3://b/p/uploads/u/"+manifest.PartialManifestFileNameGZ+"\n", stderr)
	assert.Empty(t, p.undeleted)

	// What this resume left out of its manifest, which deleteReplaced deletes
	// for any other run: the line names it too, before what a stopped cycle
	// left, and the ledger counts it.
	replacedChunk := object("p/uploads/u/shard-1/chunk-3.tar.zst", 30, before)
	f = &fakeSweep{objects: []types.Object{partial, replacedChunk, objects[0]}}
	p = cycle()
	p.replacedChunks = []manifest.ChunkEntry{{S3Key: "uploads/u/shard-1/chunk-3.tar.zst"}}
	p.resumeIdx = &resumeIndex{perChunkBytes: map[string]int64{"uploads/u/shard-1/chunk-3.tar.zst": 40}}
	p.replacedFiles = []manifest.FileEntry{{Path: "gone.txt", S3Key: "p/uploads/u/files/gone.txt", Size: 5, ObjectETag: "e", Mode: new(uint32(0o644))}}
	stderr = captureStderr(t, func() { p.sweepWith(context.Background(), f, m) })
	assert.Equal(t, []string{"ListObjectsV2"}, f.calls)
	assert.Equal(t, "⚠️  This writer's role can't delete, by design, what upload u leaves under s3://b/p/uploads/u/: "+
		"its partial manifest, which its final manifest supersedes, and 2 stored objects (45 B) this resume left out "+
		"of its manifest, which the budget counts, and 1 object (100 B) a stopped cycle stored that no manifest names, "+
		"which the budget counts. They stay billed; a role with s3:DeleteObject can delete them: "+
		"s3://b/p/uploads/u/"+manifest.PartialManifestFileNameGZ+", s3://b/p/uploads/u/files/gone.txt, "+
		"s3://b/p/uploads/u/shard-1/chunk-3.tar.zst, s3://b/p/uploads/u/shard-0/chunk-900.tar.zst\n", stderr)
	assert.Equal(t, map[types.StorageClass]ClassTotal{types.StorageClassStandard: {Objects: 3, Bytes: 145, Stored: 145,
		Estimated: true}}, p.undeleted, "the replaced objects, by what the partial manifest recorded of them, and the "+
		"stopped cycle's: the chunk's size isn't proven")

	f = &fakeSweep{listErr: errors.New("AccessDenied: no list")}
	p = cycle()
	stderr = captureStderr(t, func() { p.sweepWith(context.Background(), f, m) })
	assert.Equal(t, []string{"ListObjectsV2"}, f.calls)
	assert.Equal(t, 1, strings.Count(stderr, "\n"), "one warning: %s", stderr)
	assert.Contains(t, stderr, "Could not list s3://b/p/uploads/u/ to find what a stopped cycle left there: "+
		"AccessDenied: no list")
	assert.Contains(t, stderr, "so does the upload's partial manifest, which this writer's role can't delete")
	assert.Empty(t, p.undeleted)
}

// TestDeletePartialManifest_NotInAGhostshipCycle pins #2004: a ghostship
// cycle's resume, which runs with partial manifests on, sends no
// DeleteObject for its partial manifest, which the writer's delete-free
// role refused on every such resume. Any other resume deletes it.
func TestDeletePartialManifest_NotInAGhostshipCycle(t *testing.T) {
	var mu sync.Mutex
	var deletes []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			mu.Lock()
			deletes = append(deletes, r.URL.Path)
			mu.Unlock()
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(srv.Close)
	client := s3.New(s3.Options{Region: "us-east-1", BaseEndpoint: aws.String(srv.URL), UsePathStyle: true,
		Credentials: credentials.NewStaticCredentialsProvider("test", "test", "")})
	for _, tc := range []struct {
		cycle string
		want  []string
	}{
		{resume.CycleGhostship, nil},
		{resume.CycleSync, []string{"/b/p/uploads/u/" + manifest.PartialManifestFileNameGZ}},
		{"", []string{"/b/p/uploads/u/" + manifest.PartialManifestFileNameGZ}},
	} {
		mu.Lock()
		deletes = nil
		mu.Unlock()
		p := sweepPipeline(time.Now())
		p.config.S3Client, p.config.EnablePartialManifest, p.config.SyncCycle = client, true, tc.cycle
		b, err := manifest.NewBuilder("u", "/src", "b", "p", "us-east-1")
		require.NoError(t, err)
		p.manifestBuilder = b
		p.deletePartialManifest(context.Background())
		mu.Lock()
		assert.Equal(t, tc.want, deletes, "cycle %q", tc.cycle)
		mu.Unlock()
	}
}

// TestDeleteReplaced_NotInAGhostshipCycle pins #2004's design call for
// #1959's deleteReplaced: a ghostship cycle's resume sends no DeleteObjects
// for the stored objects it left out of its manifest, which the writer's
// delete-free role refused on every such resume; its sweep names and counts
// them (reportUnnamed). Any other resume deletes them. So does a cycle's
// resume that doesn't sweep (the single-prefix uploader's), the one way they
// are then said and counted.
func TestDeleteReplaced_NotInAGhostshipCycle(t *testing.T) {
	var mu sync.Mutex
	var deletes []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Query().Has("delete") {
			mu.Lock()
			deletes = append(deletes, r.URL.Path)
			mu.Unlock()
		}
		w.Header().Set("Content-Type", "application/xml")
		_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><DeleteResult></DeleteResult>`))
	}))
	t.Cleanup(srv.Close)
	client := s3.New(s3.Options{Region: "us-east-1", BaseEndpoint: aws.String(srv.URL), UsePathStyle: true,
		Credentials: credentials.NewStaticCredentialsProvider("test", "test", "")})
	for _, tc := range []struct {
		name, cycle string
		sweeps      bool
		want        []string
	}{
		{"a ghostship cycle", resume.CycleGhostship, true, nil},
		{"a ghostship cycle that doesn't sweep", resume.CycleGhostship, false, []string{"/b"}},
		{"a sync", resume.CycleSync, true, []string{"/b"}},
		{"an upload", "", true, []string{"/b"}},
	} {
		mu.Lock()
		deletes = nil
		mu.Unlock()
		p := sweepPipeline(time.Now())
		p.config.S3Client, p.config.SyncCycle = client, tc.cycle
		p.finalManifest = &manifest.Manifest{}
		p.multiPrefixUploader = &S3MultiPrefixUploaderStage{}
		if !tc.sweeps {
			p.s3Uploader = &S3UploaderStage{}
		}
		p.replacedChunks = []manifest.ChunkEntry{{S3Key: "uploads/u/shard-1/chunk-3.tar.zst"}}
		_ = captureStdout2004(t, func() { p.deleteReplaced(context.Background()) })
		mu.Lock()
		assert.Equal(t, tc.want, deletes, tc.name)
		mu.Unlock()
	}
}

// TestSweepResumed_OnlyAResumeWhoseManifestNamesWhatItStored: the sweep runs
// only for a resume, and only when the manifest names what the run stored:
// the single-prefix uploader's chunks are never recorded, so it would take
// each for a stopped run's (#2004).
func TestSweepResumed_OnlyAResumeWhoseManifestNamesWhatItStored(t *testing.T) {
	var mu sync.Mutex
	requests := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests++
		mu.Unlock()
		w.Header().Set("Content-Type", "application/xml")
		if r.URL.Query().Has("uploads") {
			_, _ = io.WriteString(w, `<ListMultipartUploadsResult/>`)
			return
		}
		_, _ = io.WriteString(w, `<ListBucketResult/>`)
	}))
	t.Cleanup(srv.Close)
	client := s3.New(s3.Options{Region: "us-east-1", BaseEndpoint: aws.String(srv.URL), UsePathStyle: true,
		Credentials: credentials.NewStaticCredentialsProvider("test", "test", "")})
	for _, tc := range []struct {
		name string
		set  func(p *Pipeline)
		want bool
	}{
		{"a resume with the multi-prefix uploader", func(p *Pipeline) { p.multiPrefixUploader = &S3MultiPrefixUploaderStage{} }, true},
		{"a resume with the direct uploader", func(p *Pipeline) { p.directUploader = &DirectUploaderStage{} }, true},
		{"not a resume", func(p *Pipeline) {
			p.multiPrefixUploader = &S3MultiPrefixUploaderStage{}
			p.config.ResumeUploadID = ""
		}, false},
		{"the single-prefix uploader", func(p *Pipeline) { p.s3Uploader = &S3UploaderStage{} }, false},
		{"no uploader", func(*Pipeline) {}, false},
		{"no run start", func(p *Pipeline) {
			p.multiPrefixUploader = &S3MultiPrefixUploaderStage{}
			p.runStarted = time.Time{}
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mu.Lock()
			requests = 0
			mu.Unlock()
			p := sweepPipeline(time.Now())
			p.config.S3Client = client
			tc.set(p)
			p.sweepResumed(context.Background(), &manifest.Manifest{})
			mu.Lock()
			defer mu.Unlock()
			assert.Equal(t, tc.want, requests > 0, "%d requests", requests)
		})
	}
}

// TestSweepResumed_NotOnceInterrupted pins #2043 review N1: a resume
// interrupted once its manifest is stored, as a Ctrl-C after the response to
// its write was lost, swept on the canceled context. Every listing failed,
// and it warned that what a stopped run left couldn't be listed. It sends
// nothing now, and says once what it didn't look for.
func TestSweepResumed_NotOnceInterrupted(t *testing.T) {
	var mu sync.Mutex
	requests := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		requests++
		mu.Unlock()
		w.Header().Set("Content-Type", "application/xml")
		_, _ = io.WriteString(w, `<ListBucketResult/>`)
	}))
	t.Cleanup(srv.Close)
	client := s3.New(s3.Options{Region: "us-east-1", BaseEndpoint: aws.String(srv.URL), UsePathStyle: true,
		Credentials: credentials.NewStaticCredentialsProvider("test", "test", "")})
	for _, cycle := range []string{"", resume.CycleGhostship} {
		t.Run("cycle "+cycle, func(t *testing.T) {
			p := sweepPipeline(time.Now())
			p.config.S3Client, p.config.SyncCycle = client, cycle
			p.multiPrefixUploader = &S3MultiPrefixUploaderStage{}
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			stderr := captureStderr(t, func() { p.sweepResumed(ctx, &manifest.Manifest{}) })
			assert.NotContains(t, stderr, "Could not list")
			assert.Contains(t, stderr, "Interrupted before it looked under upload u for objects a stopped run left "+
				"there that no manifest names. The upload is complete")
			mu.Lock()
			defer mu.Unlock()
			assert.Zero(t, requests)
		})
	}
}

// TestSweepObjects_AStateWithAnUnnormalizedPrefix pins #2043 review L2. A
// resume state saved before #1012 can carry a prefix such as "p/", so the
// uploaders store its chunks at p//uploads/<id>/…. A store that maps keys
// onto a filesystem lists those under the sweep's p/uploads/<id>/, and the
// sweep, which kept p//uploads/<id>/…, deleted the manifest's own chunks.
func TestSweepObjects_AStateWithAnUnnormalizedPrefix(t *testing.T) {
	started := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	before := started.Add(-time.Hour)
	m := &manifest.Manifest{Chunks: []manifest.ChunkEntry{{S3Key: "uploads/u/shard-0/chunk-0.tar.zst"}}}
	f := &fakeSweep{objects: []types.Object{
		object("p/uploads/u/shard-0/chunk-0.tar.zst", 10, before),   // the manifest's, at p//uploads/u/
		object("p/uploads/u/shard-1/chunk-1.tar.zst", 11, before),   // this run's
		object("p/uploads/u/shard-1/chunk-999.tar.zst", 12, before), // a stopped run's
	}}
	p := sweepPipeline(started)
	p.config.S3Prefix = "p/"
	p.multiPrefixUploader = &S3MultiPrefixUploaderStage{}
	p.multiPrefixUploader.noteSent("uploads/u/shard-1/chunk-1.tar.zst")
	p.sweepWith(context.Background(), f, m)
	assert.Equal(t, []string{"p/uploads/u/shard-1/chunk-999.tar.zst"}, f.deleted)
}

// TestSweepWith_APrefixWithAnInnerDoubleSlash pins #2043's round-1 delta
// review (issuecomment-7515563377). s3://b/x//y gives the prefix x//y, which
// NormalizePrefix keeps, and S3 lists the upload's objects as stored, under
// x//y/uploads/<id>/. Round 1 kept each named key only collapsed, x/y/…, so
// none matched: an upload's sweep deleted the manifest's chunk and direct
// file and this run's chunk, and a cycle's named them as a stopped cycle's
// and counted them. Only the stopped run's object is taken now.
func TestSweepWith_APrefixWithAnInnerDoubleSlash(t *testing.T) {
	started := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	before := started.Add(-time.Hour)
	m := &manifest.Manifest{
		Chunks: []manifest.ChunkEntry{{S3Key: "uploads/u/shard-0/chunk-0.tar.zst"}},
		Files:  []manifest.FileEntry{{Path: "a.txt", S3Key: "x//y/uploads/u/files/a.txt", ObjectETag: "e", Mode: new(uint32(0o644))}},
	}
	for _, cycle := range []string{"", resume.CycleGhostship} {
		t.Run("cycle "+cycle, func(t *testing.T) {
			f := &fakeSweep{objects: []types.Object{
				object("x//y/uploads/u/shard-0/chunk-0.tar.zst", 10, before),   // the manifest's chunk
				object("x//y/uploads/u/files/a.txt", 11, before),               // the manifest's direct file
				object("x//y/uploads/u/shard-1/chunk-1.tar.zst", 13, before),   // this run's
				object("x//y/uploads/u/shard-1/chunk-999.tar.zst", 12, before), // a stopped run's
			}}
			p := sweepPipeline(started)
			p.config.S3Prefix, p.config.SyncCycle = "x//y", cycle
			p.multiPrefixUploader = &S3MultiPrefixUploaderStage{}
			p.multiPrefixUploader.noteSent("uploads/u/shard-1/chunk-1.tar.zst")
			stderr := captureStderr(t, func() { p.sweepWith(context.Background(), f, m) })
			if cycle == "" {
				assert.Equal(t, []string{"x//y/uploads/u/shard-1/chunk-999.tar.zst"}, f.deleted)
				return
			}
			assert.Empty(t, f.deleted)
			assert.Contains(t, stderr, "1 object (12 B) a stopped cycle stored that no manifest names, which the "+
				"budget counts")
			assert.Contains(t, stderr, "s3://b/x//y/uploads/u/shard-1/chunk-999.tar.zst")
			for _, k := range []string{"chunk-0", "a.txt", "chunk-1."} {
				assert.NotContains(t, stderr, k)
			}
			assert.Equal(t, map[types.StorageClass]ClassTotal{types.StorageClassStandard: {Bytes: 12, Stored: 12, Objects: 1}},
				p.undeleted, "only the stopped cycle's object is counted")
		})
	}
}

// TestSweepWith_ALegacyRoot pins #2049. A resume state saved before #1012
// can carry the prefix "p/", so the uploaders store its chunks at
// p//uploads/<id>/…, which S3 keeps apart from p/uploads/<id>/. The sweep
// listed only the latter, so what a stopped run left under the former stayed,
// billed and named nowhere. It lists both now, and keeps what the manifest
// names or this run sent in either form. A state with a normalized prefix
// lists one root, as before.
func TestSweepWith_ALegacyRoot(t *testing.T) {
	started := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	before := started.Add(-time.Hour)
	m := &manifest.Manifest{Chunks: []manifest.ChunkEntry{{S3Key: "uploads/u/shard-0/chunk-0.tar.zst"}}}
	newFake := func() *fakeSweep { // a server that ignores Prefix, as the emulator does for uploads (#1715)
		return &fakeSweep{
			objects: []types.Object{
				object("p//uploads/u/shard-0/chunk-0.tar.zst", 10, before),   // the manifest's
				object("p//uploads/u/shard-1/chunk-1.tar.zst", 11, before),   // this run's
				object("p//uploads/u/shard-1/chunk-999.tar.zst", 12, before), // a stopped run's, at the legacy root
				object("p/uploads/u/shard-0/chunk-998.tar.zst", 13, before),  // a stopped run's, at the upload's root
			},
			uploads: []types.MultipartUpload{mpu("p//uploads/u/shard-0/chunk-997.tar.zst", "legacy", before)},
		}
	}
	for _, tc := range []struct {
		prefix                   string
		lists                    int
		wantDeleted, wantAborted []string
	}{
		{"p/", 2, []string{"p/uploads/u/shard-0/chunk-998.tar.zst", "p//uploads/u/shard-1/chunk-999.tar.zst"},
			[]string{"legacy"}},
		{"p", 1, []string{"p/uploads/u/shard-0/chunk-998.tar.zst"}, nil},
	} {
		t.Run("prefix "+tc.prefix, func(t *testing.T) {
			f := newFake()
			p := sweepPipeline(started)
			p.config.S3Prefix = tc.prefix
			p.multiPrefixUploader = &S3MultiPrefixUploaderStage{}
			p.multiPrefixUploader.noteSent("uploads/u/shard-1/chunk-1.tar.zst")
			p.sweepWith(context.Background(), f, m)
			assert.Equal(t, tc.wantDeleted, f.deleted)
			assert.Equal(t, tc.wantAborted, f.aborted)
			lists := slices.DeleteFunc(slices.Clone(f.calls[:slices.Index(f.calls, "DeleteObjects")]),
				func(c string) bool { return c != "ListObjectsV2" }) // #2312: and a HEAD of each chunk
			assert.Len(t, lists, tc.lists, "%v", f.calls)
		})
	}
}

// TestDeleteReplaced_CountsWhatItDeletedByClass pins #2049: what a resume
// left out of its manifest and deleted is counted by class
// (Result.ReplacedDeleted), so the budget books the early deletion of what it
// deleted from GLACIER_IR, as it does the sweep's. What S3 refused is
// counted in Undeleted, as before.
func TestDeleteReplaced_CountsWhatItDeletedByClass(t *testing.T) {
	store := &replacedStore{refused: []string{"p/uploads/u/shard-1/chunk-4.tar.zst"},
		held: map[string]types.ObjectStorageClass{"p/uploads/u/shard-1/chunk-3.tar.zst": types.ObjectStorageClassGlacierIr,
			"p/uploads/u/shard-1/chunk-4.tar.zst": types.ObjectStorageClassGlacierIr}}
	p := sweepPipeline(time.Now())
	p.config.S3Client, p.config.S3StorageClass = store.client(t), "GLACIER_IR"
	p.replacedChunks = []manifest.ChunkEntry{{S3Key: "uploads/u/shard-1/chunk-3.tar.zst"},
		{S3Key: "uploads/u/shard-1/chunk-4.tar.zst"}}
	p.resumeIdx = &resumeIndex{perChunkBytes: map[string]int64{"uploads/u/shard-1/chunk-3.tar.zst": 4096,
		"uploads/u/shard-1/chunk-4.tar.zst": 512}}
	_ = captureStderr(t, func() { _ = captureStdout2004(t, func() { p.deleteReplaced(context.Background()) }) })
	r := &Result{}
	p.addUndeleted(r)
	r.ReplacedDeleted = p.replacedDeleted
	assert.Equal(t, map[types.StorageClass]ClassTotal{types.StorageClassGlacierIr: {Bytes: 4096, Stored: 4096, Objects: 1,
		Estimated: true}}, r.ReplacedDeleted, "its files' bytes: the chunk entry proves no size")
	assert.Equal(t, ClassTotal{Bytes: 512, Stored: 512, Objects: 1, Estimated: true}, r.Undeleted,
		"its files' bytes: the chunk entry proves no size")
}

func TestSweptBytes(t *testing.T) {
	for n, want := range map[int64]string{0: "0 B", 1023: "1023 B", 1024: "1.0 KiB", 5000: "4.9 KiB",
		3 << 20: "3.0 MiB", 5 << 30: "5.0 GiB"} {
		assert.Equal(t, want, sweptBytes(n), "%d", n)
	}
}

// TestResult_DeletedSmallIn pins #2275: of what a resume deleted in a class,
// what its sweep deleted and what deleteReplaced did, the objects under
// 128 KB, where it knows each one's size.
func TestResult_DeletedSmallIn(t *testing.T) {
	var swept SweepTotal
	swept.noteDeleted(types.StorageClassStandardIa, 3000)
	swept.noteDeleted(types.StorageClassStandardIa, 1<<20)
	p := &Pipeline{}
	p.noteReplacedDeleted(types.StorageClassStandardIa, ClassTotal{Bytes: 9, Stored: 2000, Objects: 1})
	p.noteReplacedDeleted(types.StorageClassGlacierIr, ClassTotal{Bytes: 9, Stored: 9, Objects: 1, Estimated: true})
	r := &Result{Swept: swept, ReplacedDeleted: p.replacedDeleted, ReplacedSmallByClass: p.replacedSmall}
	if got := r.DeletedSmallIn(types.StorageClassStandardIa); assert.NotNil(t, got) {
		assert.Equal(t, pricingfallback.SmallObjectsOf(3000, 2000), *got, "the sweep's and deleteReplaced's")
	}
	assert.Nil(t, r.DeletedSmallIn(types.StorageClassGlacierIr), "an estimate of what S3 stored of one")
	assert.Nil(t, r.DeletedSmallIn(types.StorageClassStandard), "nothing deleted there")
	assert.Nil(t, (*Result)(nil).DeletedSmallIn(types.StorageClassStandardIa))
}

// TestSweepTotal_NoteDeletedMakesEachMap pins #2275 review nit 3: a
// SweepTotal whose ByClass is set, but not its SmallByClass, counts an
// object it deletes in both, where it wrote to a nil map.
func TestSweepTotal_NoteDeletedMakesEachMap(t *testing.T) {
	s := SweepTotal{ByClass: map[types.StorageClass]ClassTotal{types.StorageClassStandardIa: {Bytes: 5, Stored: 5, Objects: 1}}}
	require.NotPanics(t, func() { s.noteDeleted(types.StorageClassStandardIa, 10) })
	assert.Equal(t, ClassTotal{Bytes: 15, Stored: 15, Objects: 2}, s.ByClass[types.StorageClassStandardIa])
	assert.Equal(t, SmallTotal{Sized: 1, Small: pricingfallback.SmallObjectsOf(10)}, s.SmallByClass[types.StorageClassStandardIa])
}
