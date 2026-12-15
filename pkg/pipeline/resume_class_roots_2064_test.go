package pipeline

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"

	"github.com/scttfrdmn/cargoship/pkg/chunking"
)

// classRootLister is a listObjectsAPI holding objects. It lists those under the
// request's Prefix, as S3 does, in one page, and records each prefix listed.
type classRootLister struct {
	objects []types.Object

	mu     sync.Mutex
	listed []string
}

func (f *classRootLister) ListObjectsV2(_ context.Context, in *s3.ListObjectsV2Input,
	_ ...func(*s3.Options)) (*s3.ListObjectsV2Output, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.listed = append(f.listed, aws.ToString(in.Prefix))
	out := &s3.ListObjectsV2Output{}
	for _, o := range f.objects {
		if strings.HasPrefix(aws.ToString(o.Key), aws.ToString(in.Prefix)) {
			out.Contents = append(out.Contents, o)
		}
	}
	return out, nil
}

// legacyChunk is where a resume state saved before #1012, with the prefix
// "p/", has its chunk stored: under the legacy root p//uploads/u/, which S3
// keeps apart from p/uploads/u/ (objectKeyFor).
const legacyChunk = "p//uploads/u/shard-0/chunk-0.tar.zst"

// legacyResume is resumedPipeline for that state, under tier, with its
// chunk held in DEEP_ARCHIVE, where a lifecycle rule moved it.
func legacyResume(tier *StorageTierSelector) (*Pipeline, chunking.File, *classRootLister) {
	lister := &classRootLister{objects: []types.Object{
		{Key: aws.String(legacyChunk), StorageClass: types.ObjectStorageClassDeepArchive},
	}}
	p, f := resumedPipeline(lister, tier)
	p.config.S3Prefix = "p/"
	return p, f, lister
}

// TestResumedClass_ListsALegacyStatesRoots pins #2064. Under --auto-tier
// resumedClass listed only the upload's uploads/<id>/ under the prefix
// normalized, so a "p/" state's chunk, stored at p//uploads/<id>/…, wasn't
// found. Each of its three callers took the class this run picks instead of
// the one S3 holds the chunk in: a stored chunk the resume skips, the tier
// the scan gives a stored file, and an object a resume couldn't delete. It
// lists each of the upload's roots now (sweepRoots).
func TestResumedClass_ListsALegacyStatesRoots(t *testing.T) {
	ctx := context.Background()
	sel := &StorageTierSelector{Enabled: true, DefaultClass: types.StorageClassStandard, HotDays: 30, ColdDays: 90,
		ArchiveDays: 180}
	t.Run("a stored chunk the resume skips", func(t *testing.T) {
		p, file, lister := legacyResume(sel)
		cfg := &S3UploaderConfig{Prefix: "p/", StorageClass: types.StorageClassStandard}
		job := &Job{Chunk: chunking.Chunk{Files: []chunking.File{file}}}
		assert.Equal(t, types.StorageClassDeepArchive, p.resumedChunkClass(ctx, job, cfg))
		assert.Equal(t, []string{"p/uploads/u/", "p//uploads/u/"}, lister.listed, "each root, once")
	})
	t.Run("the tier the scan gives a stored file", func(t *testing.T) {
		p, f, _ := legacyResume(sel)
		s := &ScannerStage{config: &ScannerConfig{TierSelector: sel, TierChunkingStrategy: "tier-aware"}, pipeline: p}
		class, ok := s.storedTier(ctx, f.Path, f.Size, f.ModTime, scannedID(f), false)
		assert.Equal(t, types.StorageClassDeepArchive, class)
		assert.True(t, ok)
	})
	t.Run("an object the resume couldn't delete", func(t *testing.T) {
		p, _, _ := legacyResume(sel)
		p.config.S3StorageClass = "STANDARD_IA"
		p.noteUndeleted(ctx, replacedObject{key: legacyChunk, bytes: 3})
		assert.Equal(t, map[types.StorageClass]ClassTotal{types.StorageClassDeepArchive: {Bytes: 3, Objects: 1}},
			p.undeleted)
	})
}

// pagedRootLister is classRootLister with one object a page, whose listing
// of a prefix in failAt answers err on the request for that page.
type pagedRootLister struct {
	objects []types.Object
	failAt  map[string]int
	err     error

	mu     sync.Mutex
	listed []string
}

func (f *pagedRootLister) ListObjectsV2(_ context.Context, in *s3.ListObjectsV2Input,
	_ ...func(*s3.Options)) (*s3.ListObjectsV2Output, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	prefix, page := aws.ToString(in.Prefix), 0
	if in.ContinuationToken != nil {
		page, _ = strconv.Atoi(aws.ToString(in.ContinuationToken))
	}
	if page == 0 {
		f.listed = append(f.listed, prefix)
	}
	if at, ok := f.failAt[prefix]; ok && at == page {
		return nil, f.err
	}
	var under []types.Object
	for _, o := range f.objects {
		if strings.HasPrefix(aws.ToString(o.Key), prefix) {
			under = append(under, o)
		}
	}
	out := &s3.ListObjectsV2Output{}
	if page < len(under) {
		out.Contents = under[page : page+1]
	}
	if page+1 < len(under) {
		out.IsTruncated, out.NextContinuationToken = aws.Bool(true), aws.String(strconv.Itoa(page+1))
	}
	return out, nil
}

// TestResumedClass_AFailedListingOfOneRootKeepsTheRest pins #2080 review's
// Low. The normalized root is listed first, so a listing of it that failed,
// a 5xx or a denial, and stopped the others would put a legacy state's
// chunks back in the rule's class. A listing that fails doesn't stop the
// others, keeps the pages it read before it failed, and is warned of, naming
// its root.
func TestResumedClass_AFailedListingOfOneRootKeepsTheRest(t *testing.T) {
	ctx := context.Background()
	sel := &StorageTierSelector{Enabled: true, DefaultClass: types.StorageClassStandard, HotDays: 30, ColdDays: 90,
		ArchiveDays: 180}
	cfg := &S3UploaderConfig{Prefix: "p/", StorageClass: types.StorageClassStandard}
	for _, tc := range []struct {
		name   string
		failAt map[string]int
		err    error
		failed string // the root the warning names
	}{
		{"the normalized root's listing fails with a 503", map[string]int{"p/uploads/u/": 0},
			headFailure(http.StatusServiceUnavailable, "cargoship-test 2064 slow down"), "p/uploads/u/"},
		{"the normalized root's listing is denied", map[string]int{"p/uploads/u/": 0},
			headFailure(http.StatusForbidden, "cargoship-test 2064 denied"), "p/uploads/u/"},
		{"the legacy root's listing fails after its first page", map[string]int{"p//uploads/u/": 1},
			headFailure(http.StatusInternalServerError, "cargoship-test 2064 internal error"), "p//uploads/u/"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lister := &pagedRootLister{objects: []types.Object{
				{Key: aws.String(legacyChunk), StorageClass: types.ObjectStorageClassDeepArchive}, // the first page
				{Key: aws.String("p//uploads/u/shard-0/chunk-1.tar.zst"), StorageClass: types.ObjectStorageClassGlacier},
			}, failAt: tc.failAt, err: tc.err}
			p, file := resumedPipeline(lister, sel)
			p.config.S3Prefix = "p/"
			job := &Job{Chunk: chunking.Chunk{Files: []chunking.File{file}}}
			var class types.StorageClass
			var stdout string
			// #2420: the warning is on stderr.
			stderr := captureStderr(t, func() {
				stdout = captureStdout2004(t, func() { class = p.resumedChunkClass(ctx, job, cfg) })
			})
			t.Log(stderr)
			assert.Equal(t, types.StorageClassDeepArchive, class)
			assert.Equal(t, []string{"p/uploads/u/", "p//uploads/u/"}, lister.listed, "each root, once")
			assert.Equal(t, 1, strings.Count(stderr, "Warning: could not list the storage classes"), "one warning")
			assert.Contains(t, stderr, "Warning: could not list the storage classes of the objects upload u already "+
				"stored (list s3://b/"+tc.failed+": ")
			assert.NotContains(t, stdout, "Warning", "a warning on stdout")
		})
	}
}
