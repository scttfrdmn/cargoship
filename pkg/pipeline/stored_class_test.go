package pipeline

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/chunking"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestJob_StoredByClass: a job's per-class totals add up per class, an unset
// class is STANDARD, and Result sums its jobs' (#1497).
func TestJob_StoredByClass(t *testing.T) {
	a, b := &Job{}, &Job{}
	var wg sync.WaitGroup
	for range 10 { // a direct job's files finish concurrently
		wg.Add(1)
		go func() {
			defer wg.Done()
			a.addStored(types.StorageClassGlacier, 5, 1)
		}()
	}
	wg.Wait()
	a.addStored("", 7, 1)
	b.addStored(types.StorageClassGlacier, 1, 1)
	b.addStored(types.StorageClassDeepArchive, 2, 1)

	var r Result
	r.addStoredByClass(a)
	r.addStoredByClass(b)
	r.addStoredByClass(&Job{}) // stored nothing: no entry
	assert.Equal(t, map[types.StorageClass]ClassTotal{
		types.StorageClassGlacier:     {Bytes: 51, Objects: 11},
		types.StorageClassStandard:    {Bytes: 7, Objects: 1},
		types.StorageClassDeepArchive: {Bytes: 2, Objects: 1},
	}, r.StoredByClass)

	assert.Nil(t, (&Result{}).StoredByClass, "a run that stored nothing has no classes")
}

// TestJob_ChunkClassIsChosenOnce: the class a chunk is sent in is chosen once,
// so a retry, and the ledger, can't see another one when the selector's answer
// moves on with the clock (#1497).
func TestJob_ChunkClassIsChosenOnce(t *testing.T) {
	cfg := &S3UploaderConfig{StorageClass: types.StorageClassStandard}
	j := &Job{Chunk: chunking.Chunk{PreAssignedTier: types.StorageClassGlacier}}
	assert.Equal(t, types.StorageClassGlacier, j.chunkClass(cfg))
	j.Chunk.PreAssignedTier = types.StorageClassDeepArchive
	assert.Equal(t, types.StorageClassGlacier, j.chunkClass(cfg), "chosen on the first call")
}

// fakeClassLister lists fixed objects, a page per call, and counts the calls.
type fakeClassLister struct {
	pages [][]types.Object
	err   error

	mu    sync.Mutex
	calls int
}

func (f *fakeClassLister) ListObjectsV2(_ context.Context, in *s3.ListObjectsV2Input, _ ...func(*s3.Options)) (*s3.ListObjectsV2Output, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if f.err != nil {
		return nil, f.err
	}
	i := 0
	if in.ContinuationToken != nil {
		i = int(aws.ToString(in.ContinuationToken)[0] - '0')
	}
	out := &s3.ListObjectsV2Output{Contents: f.pages[i]}
	if i+1 < len(f.pages) {
		out.IsTruncated = aws.Bool(true)
		out.NextContinuationToken = aws.String(string(rune('0' + i + 1)))
	}
	return out, nil
}

// resumedPipeline is a pipeline resuming upload u under prefix p, whose
// interrupted run stored one chunk holding file /src/a.
func resumedPipeline(client any, tier *StorageTierSelector) (*Pipeline, chunking.File) {
	mod := time.Unix(1_700_000_000, 0)
	m := &manifest.Manifest{
		Chunks: []manifest.ChunkEntry{{ID: 0, S3Key: "uploads/u/shard-0/chunk-0.tar.zst", UploadedAt: mod}},
		Files:  []manifest.FileEntry{{Path: "/src/a", Size: 3, ModTime: mod, S3Key: "uploads/u/shard-0/chunk-0.tar.zst"}},
	}
	p := &Pipeline{
		config: &PipelineConfig{S3Client: client, S3Bucket: "b", S3Prefix: "p", UploadID: "u",
			TierSelector: tier, Quiet: true},
		resumeIdx: newResumeIndex(m),
	}
	return p, chunking.File{Path: "/src/a", Size: 3, ModTime: mod}
}

// TestResumedClass reads the class of an object a resume skips from one
// listing of the upload, under --auto-tier only (#1497).
func TestResumedClass(t *testing.T) {
	ctx := context.Background()
	lister := &fakeClassLister{pages: [][]types.Object{
		{{Key: aws.String("p/uploads/u/shard-0/chunk-0.tar.zst"), StorageClass: types.ObjectStorageClassDeepArchive}},
		{{Key: aws.String("p/uploads/u/files/b"), StorageClass: ""}},
	}}
	p, file := resumedPipeline(lister, &StorageTierSelector{Enabled: true})
	cfg := &S3UploaderConfig{Prefix: "p", StorageClass: types.StorageClassStandard}
	job := &Job{Chunk: chunking.Chunk{Files: []chunking.File{file}}}

	assert.Equal(t, types.StorageClassDeepArchive, p.resumedChunkClass(ctx, job, cfg), "the class S3 lists for the stored chunk")
	assert.Equal(t, types.StorageClassStandard, p.resumedClass(ctx, "p/uploads/u/files/b", types.StorageClassGlacier),
		"S3 lists a STANDARD object with an empty class on some endpoints")
	assert.Equal(t, types.StorageClassGlacier, p.resumedClass(ctx, "p/uploads/u/files/missing", types.StorageClassGlacier),
		"a key the listing doesn't show is the rule's class")
	assert.Equal(t, 2, lister.calls, "one listing, a request per page, however many objects are looked up")

	// A chunk no stored chunk holds is the rule's class, without a listing.
	other := &Job{Chunk: chunking.Chunk{Files: []chunking.File{{Path: "/src/new", Size: 1}}}}
	assert.Equal(t, types.StorageClassStandard, p.resumedChunkClass(ctx, other, cfg))

	// Without --auto-tier every object is in the configured class: no listing.
	quiet := &fakeClassLister{}
	p, _ = resumedPipeline(quiet, nil)
	assert.Equal(t, types.StorageClassStandardIa, p.resumedClass(ctx, "p/uploads/u/shard-0/chunk-0.tar.zst", types.StorageClassStandardIa))
	assert.Zero(t, quiet.calls)

	// A listing that fails leaves the rule's class.
	failing := &fakeClassLister{err: errors.New("AccessDenied")}
	p, _ = resumedPipeline(failing, &StorageTierSelector{Enabled: true})
	assert.Equal(t, types.StorageClassGlacier, p.resumedClass(ctx, "p/uploads/u/shard-0/chunk-0.tar.zst", types.StorageClassGlacier))
	assert.Equal(t, types.StorageClassGlacier, p.resumedClass(ctx, "p/uploads/u/shard-0/chunk-0.tar.zst", types.StorageClassGlacier))
	assert.Equal(t, 1, failing.calls, "a failed listing isn't retried for every object")
}

// TestDirectStoreFile_SkippedFileReportsItsStoredClass: a direct file a resume
// skips reports the class StoredClass gives it, not the class this run picks.
func TestDirectStoreFile_SkippedFileReportsItsStoredClass(t *testing.T) {
	stage := &DirectUploaderStage{config: &DirectUploaderConfig{
		Prefix: "p", UploadID: "u", SourcePath: "/src",
		Stored: func(context.Context, chunking.File, string) (bool, error) { return true, nil },
		StoredClass: func(_ context.Context, key string, rule types.StorageClass) types.StorageClass {
			require.Equal(t, "p/uploads/u/files/a", key)
			require.Equal(t, types.StorageClassStandard, rule)
			return types.StorageClassDeepArchive
		},
	}}
	got, _, err := stage.storeFile(context.Background(), chunking.File{Path: "/src/a", Size: 3}, types.StorageClassStandard)
	require.NoError(t, err)
	assert.Equal(t, types.StorageClassDeepArchive, got)
}
