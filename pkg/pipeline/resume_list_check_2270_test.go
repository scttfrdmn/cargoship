package pipeline

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	smithy "github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/chunking"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// accessDenied is the error the SDK returns for a request S3 refuses: 403,
// AccessDenied.
func accessDenied() error {
	return &awshttp.ResponseError{ResponseError: &smithyhttp.ResponseError{
		Response: &smithyhttp.Response{Response: &http.Response{StatusCode: http.StatusForbidden}},
		Err:      &smithy.GenericAPIError{Code: "AccessDenied", Message: "Access Denied"}}}
}

// slowDown is the error the SDK returns for a request S3 still answers 503
// SlowDown after the SDK's retries.
func slowDown() error {
	return &awshttp.ResponseError{ResponseError: &smithyhttp.ResponseError{
		Response: &smithyhttp.Response{Response: &http.Response{StatusCode: http.StatusServiceUnavailable}},
		Err:      &smithy.GenericAPIError{Code: "SlowDown", Message: "Please reduce your request rate."}}}
}

// writeOnlyS3 is the S3 a --write-only fleet writer's role sees
// (fleet.WriterIAMPolicy, #1610). The role may s3:GetObject its manifests
// alone, so a HeadObject of a chunk or a direct file is refused, 403
// AccessDenied, and s3:ListBucket its own prefix, so ListObjectsV2 lists
// what is stored there. It lists, as S3 does, the keys under the request's
// Prefix in order, pageSize at a time (1,000 for 0), and URL-encoded, saying
// so, when the request asks for that and urlEncoded is set. With readable,
// it is a role that may read the data: a HEAD answers from sizes, 404 for a
// key it doesn't hold. The first failLists listings fail, 503 SlowDown, as
// one that outlasts the SDK's retries does, and with block, each listing
// waits for it to be closed, or for its context to end.
type writeOnlyS3 struct {
	sizes      map[string]int64  // the objects stored, by key
	etags      map[string]string // their ETags, by key, where set (#2700); "e" elsewhere, noETag for none
	listErr    error             // every listing's answer, when set
	failLists  int
	block      chan struct{}
	pageSize   int
	urlEncoded bool
	readable   bool

	mu     sync.Mutex
	heads  int
	listed []string // the Prefix of each listing, once for all its pages
}

func (f *writeOnlyS3) HeadObject(_ context.Context, in *s3.HeadObjectInput, _ ...func(*s3.Options)) (*s3.HeadObjectOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.heads++
	if !f.readable {
		return nil, accessDenied()
	}
	n, ok := f.sizes[aws.ToString(in.Key)]
	if !ok {
		return nil, &types.NotFound{}
	}
	return &s3.HeadObjectOutput{ContentLength: aws.Int64(n), ETag: f.etag(aws.ToString(in.Key))}, nil
}

func (f *writeOnlyS3) ListObjectsV2(ctx context.Context, in *s3.ListObjectsV2Input,
	_ ...func(*s3.Options)) (*s3.ListObjectsV2Output, error) {
	prefix, after := aws.ToString(in.Prefix), aws.ToString(in.ContinuationToken)
	f.mu.Lock()
	if after == "" {
		f.listed = append(f.listed, prefix)
	}
	f.mu.Unlock()
	if f.block != nil {
		select {
		case <-f.block:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.listErr != nil {
		return nil, f.listErr
	}
	if f.failLists > 0 {
		f.failLists--
		return nil, slowDown()
	}
	var keys []string
	for k := range f.sizes {
		if strings.HasPrefix(k, prefix) && k > after {
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)
	n := f.pageSize
	if n == 0 {
		n = 1000
	}
	out := &s3.ListObjectsV2Output{IsTruncated: aws.Bool(len(keys) > n)}
	if len(keys) > n {
		keys = keys[:n]
		out.NextContinuationToken = aws.String(keys[n-1])
	}
	encode := f.urlEncoded && in.EncodingType == types.EncodingTypeUrl
	if encode {
		out.EncodingType = types.EncodingTypeUrl
	}
	for _, k := range keys {
		listed := k
		if encode {
			listed = url.QueryEscape(k)
		}
		out.Contents = append(out.Contents, types.Object{Key: aws.String(listed), Size: aws.Int64(f.sizes[k]), ETag: f.etag(k)})
	}
	return out, nil
}

// etag is the ETag f stores the object at key at, or nil where it sets none.
func (f *writeOnlyS3) etag(key string) *string {
	if e, ok := f.etags[key]; ok {
		if e == noETag {
			return nil
		}
		return aws.String(e)
	}
	return aws.String(`"e"`) // #3170: S3 gives one for every object, as a direct file records it
}

// noETag is the ETag of writeOnlyS3's etags for an object S3 gives none for.
const noETag = "(none)"

func (f *writeOnlyS3) state() (heads int, listed []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.heads, append([]string(nil), f.listed...)
}

// recordedState is storedState as a writer of format 2.1 records it, chunk
// 3's size proven by its checksum (manifest.StoredChunkSize).
func recordedState() *manifest.Manifest {
	m := storedState()
	m.Version = manifest.ManifestVersion
	m.Chunks[0].Checksum = "sha256:x"
	return m
}

// TestAlreadyStored_AWriteOnlyWritersResume pins #2270 for chunks. Since
// #2201 a resume HEADed each stored chunk it would skip, and failed on any
// answer but a 404. A --write-only fleet writer's role may not HEAD a chunk
// (s3:GetObject is on its manifests alone), so every resume of a failed
// cycle failed on its first stored chunk, `check stored chunk …: … 403`. It
// may list its own prefix, and the check lists the upload's root now, once:
// a chunk listed at its recorded size is skipped, and one not listed, or
// listed at another size, is uploaded again. Where the listing fails, the
// check falls back to the HEAD the role is refused, and fails, naming both.
func TestAlreadyStored_AWriteOnlyWritersResume(t *testing.T) {
	const key, other = "pfx/uploads/u/shard-0/chunk-3.tar.zst", "pfx/uploads/u/shard-1/chunk-7.tar.zst"
	job := &Job{S3Key: "uploads/u/shard-2/chunk-9.tar.zst", Chunk: chunking.Chunk{ID: 3, Files: files(
		chunking.File{Path: "a", Size: 1, ModTime: t0}, chunking.File{Path: "b", Size: 2, ModTime: t0})}}
	many := map[string]int64{key: 100}
	for i := range 9 {
		many[fmt.Sprintf("pfx/uploads/u/shard-0/chunk-%d.tar", i)] = 1 // listed before chunk-3.tar.zst
		many[fmt.Sprintf("pfx/uploads/u/shard-9/chunk-%d.tar", i)] = 1 // and after
	}
	for _, tc := range []struct {
		name    string
		state   func() *manifest.Manifest
		s3      *writeOnlyS3
		want    bool
		wantErr bool
	}{
		{name: "stored at its recorded size", state: recordedState, s3: &writeOnlyS3{sizes: map[string]int64{key: 100, other: 50}}, want: true},
		{name: "gone", state: recordedState, s3: &writeOnlyS3{sizes: map[string]int64{other: 50}}},
		{name: "another size", state: recordedState, s3: &writeOnlyS3{sizes: map[string]int64{key: 99}}},
		{name: "its size an estimate, any size", state: storedState, s3: &writeOnlyS3{sizes: map[string]int64{key: 7}}, want: true},
		{name: "gone, its size an estimate", state: storedState, s3: &writeOnlyS3{sizes: map[string]int64{other: 50}}},
		{name: "only a longer key listed", state: recordedState, s3: &writeOnlyS3{sizes: map[string]int64{key + ".x": 100}}},
		{name: "on a later page", state: recordedState, s3: &writeOnlyS3{sizes: many, pageSize: 2}, want: true},
		{name: "the listing fails", state: recordedState, s3: &writeOnlyS3{listErr: accessDenied()}, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &Pipeline{config: &PipelineConfig{ResumeMode: true}, resumeIdx: quickRelists(newResumeIndex(tc.state()))}
			got, err := p.alreadyStored(context.Background(), job, tc.s3, "bkt", "pfx")
			if tc.wantErr {
				require.Error(t, err, "a chunk the resume can't check isn't skipped")
				assert.Contains(t, err.Error(), "check stored chunk "+key)
				assert.ErrorIs(t, err, tc.s3.listErr, "the listing's error")
				assert.Contains(t, err.Error(), "a HEAD of it failed", "and the HEAD's it fell back to")
				return
			}
			require.NoError(t, err, "a write-only writer's resume must not fail on the HEAD its role is denied")
			assert.Equal(t, tc.want, got)
			heads, listed := tc.s3.state()
			assert.Zero(t, heads, "no HEAD, which the writer's role is denied")
			assert.Equal(t, []string{"pfx/uploads/u/"}, listed, "one listing, of the upload's own root")
		})
	}

	t.Run("a job no stored chunk holds lists nothing", func(t *testing.T) {
		s3 := &writeOnlyS3{sizes: map[string]int64{key: 100}}
		p := &Pipeline{config: &PipelineConfig{ResumeMode: true}, resumeIdx: newResumeIndex(recordedState())}
		got, err := p.alreadyStored(context.Background(), &Job{Chunk: chunking.Chunk{Files: files(
			chunking.File{Path: "a", Size: 1, ModTime: t0})}}, s3, "bkt", "pfx")
		require.NoError(t, err)
		assert.False(t, got)
		_, listed := s3.state()
		assert.Empty(t, listed)
	})
}

// TestAlreadyStored_OneListingForTheUpload: the chunks a resume skips are
// checked against one listing of the upload's root, made by the first check,
// however many uploader workers check at once (#2270). A HEAD each was a
// request per chunk; a listing is one per 1,000 objects.
func TestAlreadyStored_OneListingForTheUpload(t *testing.T) {
	s3 := &writeOnlyS3{sizes: map[string]int64{
		"pfx/uploads/u/shard-0/chunk-3.tar.zst": 100, "pfx/uploads/u/shard-1/chunk-7.tar.zst": 50}}
	p := &Pipeline{config: &PipelineConfig{ResumeMode: true}, resumeIdx: newResumeIndex(recordedState())}
	jobs := []*Job{
		{Chunk: chunking.Chunk{Files: files(chunking.File{Path: "a", Size: 1, ModTime: t0}, chunking.File{Path: "b", Size: 2, ModTime: t0})}},
		{Chunk: chunking.Chunk{Files: files(chunking.File{Path: "c", Size: 3, ModTime: t0})}},
	}
	var wg sync.WaitGroup
	got := make([]bool, 16)
	errs := make([]error, 16)
	for i := range got {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got[i], errs[i] = p.alreadyStored(context.Background(), jobs[i%2], s3, "bkt", "pfx")
		}()
	}
	wg.Wait()
	for i := range got {
		require.NoError(t, errs[i])
		assert.True(t, got[i], "check %d", i)
	}
	heads, listed := s3.state()
	assert.Zero(t, heads)
	assert.Equal(t, []string{"pfx/uploads/u/"}, listed, "the upload's root, listed once")
}

// TestAlreadyStored_ListsTheRootTheChunkIsStoredUnder: a resume state saved
// before #1012 carries a prefix such as "p/", so its chunks are stored at
// p//uploads/<id>/… (objectKeyFor), which S3 keeps apart from p/uploads/<id>/.
// The check lists the root the chunk is stored under, and that root only.
func TestAlreadyStored_ListsTheRootTheChunkIsStoredUnder(t *testing.T) {
	for _, tc := range []struct{ prefix, key, root string }{
		{"p/", "p//uploads/u/shard-0/chunk-3.tar.zst", "p//uploads/u/"},
		{"", "uploads/u/shard-0/chunk-3.tar.zst", "uploads/u/"},
		{"a/b", "a/b/uploads/u/shard-0/chunk-3.tar.zst", "a/b/uploads/u/"},
	} {
		t.Run(fmt.Sprintf("prefix %q", tc.prefix), func(t *testing.T) {
			s3 := &writeOnlyS3{sizes: map[string]int64{tc.key: 100,
				// Under the root normalized, which isn't where the chunk is.
				strings.Replace(tc.key, "//", "/", 1) + ".x": 100}}
			p := &Pipeline{config: &PipelineConfig{ResumeMode: true}, resumeIdx: newResumeIndex(recordedState())}
			got, err := p.alreadyStored(context.Background(), &Job{Chunk: chunking.Chunk{Files: files(
				chunking.File{Path: "a", Size: 1, ModTime: t0}, chunking.File{Path: "b", Size: 2, ModTime: t0})}},
				s3, "bkt", tc.prefix)
			require.NoError(t, err)
			assert.True(t, got)
			_, listed := s3.state()
			assert.Equal(t, []string{tc.root}, listed)
		})
	}
}

// TestDirectFileStored_AWriteOnlyWritersResume pins #2270 for direct mode,
// as TestAlreadyStored_AWriteOnlyWritersResume does for chunks. The writer's
// policy denies a GetObject of uploads/*/files/* outright, so a resume of a
// direct cycle failed on the first file it would skip, `check stored file
// …: … 403`. The check lists the upload's root now.
func TestDirectFileStored_AWriteOnlyWritersResume(t *testing.T) {
	const key = "pfx/uploads/u/files/a"
	a := chunking.File{Path: "/src/a", Size: 1, ModTime: t0}
	for _, tc := range []struct {
		name    string
		s3      *writeOnlyS3
		want    bool
		wantErr bool
	}{
		{name: "stored at its recorded size", s3: &writeOnlyS3{sizes: map[string]int64{key: 1, "pfx/uploads/u/files/b": 2}}, want: true},
		{name: "gone", s3: &writeOnlyS3{sizes: map[string]int64{"pfx/uploads/u/files/b": 2}}},
		{name: "another size", s3: &writeOnlyS3{sizes: map[string]int64{key: 7}}},
		{name: "only a longer key listed", s3: &writeOnlyS3{sizes: map[string]int64{key + "b": 1}}},
		{name: "the listing fails", s3: &writeOnlyS3{listErr: accessDenied()}, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &Pipeline{config: &PipelineConfig{ResumeMode: true, S3Prefix: "pfx", UploadID: "u"},
				resumeIdx: quickRelists(newResumeIndex(directStoredState()))}
			got, err := p.directFileStored(context.Background(), a, key, tc.s3, "bkt")
			if tc.wantErr {
				require.Error(t, err, "a file the resume can't check isn't skipped")
				assert.Contains(t, err.Error(), "check stored file "+key)
				assert.ErrorIs(t, err, tc.s3.listErr, "the listing's error")
				assert.Contains(t, err.Error(), "a HEAD of it failed", "and the HEAD's it fell back to")
				return
			}
			require.NoError(t, err, "a write-only writer's resume must not fail on the HEAD its role is denied")
			assert.Equal(t, tc.want, got)
			heads, listed := tc.s3.state()
			assert.Zero(t, heads, "no HEAD, which the writer's role is denied")
			assert.Equal(t, []string{"pfx/uploads/u/"}, listed, "one listing, of the upload's own root")
		})
	}
}

// TestDirectFileStored_ListsEachRootOnce: the files a direct resume skips
// share one listing, and a key that holds a character XML 1.0 can't carry
// is found in S3's URL-encoded listing (#2270). A file recorded at the key a
// release before #2052 gave it, under the prefix cleaned, or with the
// leading slash of a prefix a state before #1012 carries, is listed under
// that root.
func TestDirectFileStored_ListsEachRootOnce(t *testing.T) {
	mode := uint32(0o640)
	odd := "a b+c%\x01é.txt"
	for _, tc := range []struct {
		name, prefix, recorded, key, root string
	}{
		{"this run's key", "pfx", "pfx/uploads/u/files/" + odd, "pfx/uploads/u/files/" + odd, "pfx/uploads/u/"},
		{"x//y, stored before #2052", "x//y", "x/y/uploads/u/files/" + odd, "x//y/uploads/u/files/" + odd, "x/y/uploads/u/"},
		{"/p, saved before #1012", "/p", "/p/uploads/u/files/" + odd, "p/uploads/u/files/" + odd, "/p/uploads/u/"},
		{"the bucket root", "", "uploads/u/files/" + odd, "uploads/u/files/" + odd, "uploads/u/"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s3 := &writeOnlyS3{sizes: map[string]int64{tc.recorded: 1, tc.recorded + "-2": 2, tc.key + "-x": 1}, urlEncoded: true}
			recorded := &manifest.Manifest{Version: manifest.ManifestVersion, UploadID: "u", Prefix: tc.prefix,
				Files: []manifest.FileEntry{
					{Path: "/src/" + odd, Size: 1, ModTime: t0, S3Key: tc.recorded, Mode: &mode, ObjectETag: "e"},
					{Path: "/src/" + odd + "-2", Size: 2, ModTime: t0, S3Key: tc.recorded + "-2", Mode: &mode, ObjectETag: "e"},
				}}
			p := &Pipeline{config: &PipelineConfig{ResumeMode: true, S3Prefix: tc.prefix, UploadID: "u"},
				resumeIdx: newResumeIndex(recorded)}
			for _, f := range []struct {
				name string
				size int64
			}{{odd, 1}, {odd + "-2", 2}} {
				got, err := p.directFileStored(context.Background(), chunking.File{Path: "/src/" + f.name, Size: f.size, ModTime: t0},
					strings.TrimSuffix(tc.key, odd)+f.name, s3, "bkt")
				require.NoError(t, err)
				assert.True(t, got, "%q is stored at %q", f.name, tc.recorded)
			}
			heads, listed := s3.state()
			assert.Zero(t, heads)
			assert.Equal(t, []string{tc.root}, listed, "the root the files are recorded under, listed once")
		})
	}
}

// quickRelists has the check of ix list a root again at once, where it
// waits a second and more, so a test of a listing that fails doesn't wait.
func quickRelists(ix *resumeIndex) *resumeIndex {
	ix.listed.retryDelay = time.Nanosecond
	return ix
}

// TestStoredSize_AListingThatFailsFallsBackToAHead: where the listing of the
// upload's root fails, each object the resume would skip is HEADed, as the
// check did before #2270, so a role or a store that answers a HEAD and not
// that listing resumes as it did (#1896's resume past a refused listing, for
// one). A HEAD that is refused too fails the check
// (TestAlreadyStored_AWriteOnlyWritersResume). #2270 review: the listing is
// made storedListAttempts times first, and not again for each object; the
// fallback is warned of once.
func TestStoredSize_AListingThatFailsFallsBackToAHead(t *testing.T) {
	const key, other = "pfx/uploads/u/shard-0/chunk-3.tar.zst", "pfx/uploads/u/shard-1/chunk-7.tar.zst"
	jobs := chunkJobs()
	recorded7 := func() *manifest.Manifest {
		m := recordedState()
		m.Chunks[1].Checksum = "sha256:y"
		return m
	}
	root := []string{"pfx/uploads/u/", "pfx/uploads/u/", "pfx/uploads/u/"}
	for _, tc := range []struct {
		name         string
		sizes        map[string]int64
		want3, want7 bool
	}{
		{"both stored", map[string]int64{key: 100, other: 50}, true, true},
		{"one gone", map[string]int64{other: 50}, false, true},
		{"one of another size", map[string]int64{key: 100, other: 49}, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s3 := &writeOnlyS3{sizes: tc.sizes, listErr: errors.New("cargoship-test 2270: listing refused"), readable: true}
			p := &Pipeline{config: &PipelineConfig{ResumeMode: true}, resumeIdx: quickRelists(newResumeIndex(recorded7()))}
			warned := captureStderr(t, func() {
				for _, c := range []struct {
					job  *Job
					want bool
				}{{jobs[0], tc.want3}, {jobs[1], tc.want7}} {
					got, err := p.alreadyStored(context.Background(), c.job, s3, "bkt", "pfx")
					require.NoError(t, err, "a HEAD checks what the listing couldn't")
					assert.Equal(t, c.want, got)
				}
			})
			heads, listed := s3.state()
			assert.Equal(t, 2, heads, "a HEAD of each")
			assert.Equal(t, root, listed, "the root, tried storedListAttempts times, and not again for the second chunk")
			assert.Equal(t, 1, strings.Count(warned, "Could not list what the upload stored"), warned)
			assert.Contains(t, warned, "listing refused", "the warning names the listing's error")
		})
	}

	t.Run("direct", func(t *testing.T) {
		s3 := &writeOnlyS3{sizes: map[string]int64{"pfx/uploads/u/files/a": 1}, listErr: errors.New("refused"), readable: true}
		p := &Pipeline{config: &PipelineConfig{ResumeMode: true, S3Prefix: "pfx", UploadID: "u"},
			resumeIdx: quickRelists(newResumeIndex(directStoredState()))}
		captureStderr(t, func() {
			got, err := p.directFileStored(context.Background(), chunking.File{Path: "/src/a", Size: 1, ModTime: t0},
				"pfx/uploads/u/files/a", s3, "bkt")
			require.NoError(t, err)
			assert.True(t, got, "stored, as its HEAD shows")
			got, err = p.directFileStored(context.Background(), chunking.File{Path: "/src/b", Size: 2, ModTime: t0},
				"pfx/uploads/u/files/b", s3, "bkt")
			require.NoError(t, err)
			assert.False(t, got, "gone, as its HEAD shows: sent again")
		})
		heads, listed := s3.state()
		assert.Equal(t, 2, heads)
		assert.Equal(t, root, listed)
	})

	t.Run("one warning a resume, of each root it couldn't list", func(t *testing.T) {
		s3 := &writeOnlyS3{sizes: map[string]int64{"a/uploads/u/files/x": 1, "b/uploads/u/files/x": 1},
			listErr: errors.New("refused"), readable: true}
		ix := quickRelists(newResumeIndex(&manifest.Manifest{}))
		warned := captureStderr(t, func() {
			for range 2 {
				for _, r := range []string{"a/uploads/u/", "b/uploads/u/"} {
					n, _, ok, err := ix.storedSize(context.Background(), s3, "bkt", r, r+"files/x")
					require.NoError(t, err)
					assert.True(t, ok)
					assert.Equal(t, int64(1), n)
				}
			}
		})
		heads, listed := s3.state()
		assert.Equal(t, 4, heads)
		assert.Len(t, listed, 2*storedListAttempts, "each root, storedListAttempts times")
		assert.Equal(t, 1, strings.Count(warned, "Could not list what the upload stored"), warned)
	})
}

// TestDirectFileStored_AClientThatOnlyHEADs: the pipeline's S3 client is an
// interface{}, and the direct check took it only where it could list, so a
// client that could HEAD and not list checked nothing, and every stored file
// was sent again (#2270 review). It HEADs each file, as before #2270.
func TestDirectFileStored_AClientThatOnlyHEADs(t *testing.T) {
	p := &Pipeline{config: &PipelineConfig{ResumeMode: true, S3Prefix: "pfx", UploadID: "u"},
		resumeIdx: newResumeIndex(directStoredState())}
	head := &fakeHead{size: 1}
	got, err := p.directFileStored(context.Background(), chunking.File{Path: "/src/a", Size: 1, ModTime: t0},
		"pfx/uploads/u/files/a", head, "bkt")
	require.NoError(t, err)
	assert.True(t, got, "stored, as its HEAD shows")
	assert.Equal(t, []string{"pfx/uploads/u/files/a"}, head.keys)

	head = &fakeHead{err: accessDenied()}
	_, err = p.directFileStored(context.Background(), chunking.File{Path: "/src/a", Size: 1, ModTime: t0},
		"pfx/uploads/u/files/a", head, "bkt")
	require.Error(t, err, "a HEAD that fails fails the check, as before")
	assert.Contains(t, err.Error(), "check stored file pfx/uploads/u/files/a")
	assert.NotContains(t, err.Error(), "list", "nothing was listed")
}

// chunkJobs are the jobs of the two chunks recordedState records stored:
// chunk 3, a and b, and chunk 7, c.
func chunkJobs() []*Job {
	return []*Job{
		{Chunk: chunking.Chunk{Files: files(chunking.File{Path: "a", Size: 1, ModTime: t0}, chunking.File{Path: "b", Size: 2, ModTime: t0})}},
		{Chunk: chunking.Chunk{Files: files(chunking.File{Path: "c", Size: 3, ModTime: t0})}},
	}
}

// TestStoredListings_AListingThatFailsOnceIsMadeAgain pins the #2270 review.
// The check made its listing once a resume, and kept a failure for every
// check after it: one 503 SlowDown that outlasted the SDK's retries sent
// each to the HEAD a --write-only writer's role is refused, and the resume
// failed as #2270 did. A listing that fails is made again, by the check that
// made it, while the checks of the root's other objects wait for it.
func TestStoredListings_AListingThatFailsOnceIsMadeAgain(t *testing.T) {
	t.Run("chunks", func(t *testing.T) {
		s3 := &writeOnlyS3{failLists: 1, sizes: map[string]int64{
			"pfx/uploads/u/shard-0/chunk-3.tar.zst": 100, "pfx/uploads/u/shard-1/chunk-7.tar.zst": 50}}
		p := &Pipeline{config: &PipelineConfig{ResumeMode: true}, resumeIdx: newResumeIndex(recordedState())}
		jobs := chunkJobs()
		var wg sync.WaitGroup
		got := make([]bool, 16)
		errs := make([]error, 16)
		for i := range got {
			wg.Add(1)
			go func() {
				defer wg.Done()
				got[i], errs[i] = p.alreadyStored(context.Background(), jobs[i%2], s3, "bkt", "pfx")
			}()
		}
		wg.Wait()
		for i := range got {
			require.NoError(t, errs[i], "check %d: a listing that failed once must not fail the resume", i)
			assert.True(t, got[i], "check %d", i)
		}
		heads, listed := s3.state()
		assert.Zero(t, heads, "no HEAD, which the writer's role is denied")
		assert.Equal(t, []string{"pfx/uploads/u/", "pfx/uploads/u/"}, listed, "listed again after its failure, and not after that")
	})

	t.Run("direct", func(t *testing.T) {
		s3 := &writeOnlyS3{failLists: 1, sizes: map[string]int64{"pfx/uploads/u/files/a": 1, "pfx/uploads/u/files/b": 2}}
		p := &Pipeline{config: &PipelineConfig{ResumeMode: true, S3Prefix: "pfx", UploadID: "u"},
			resumeIdx: newResumeIndex(directStoredState())}
		for _, f := range []chunking.File{{Path: "/src/a", Size: 1, ModTime: t0}, {Path: "/src/b", Size: 2, ModTime: t0}} {
			got, err := p.directFileStored(context.Background(), f, "pfx/uploads/u/files/"+path.Base(f.Path), s3, "bkt")
			require.NoError(t, err, "a listing that failed once must not fail the resume")
			assert.True(t, got, f.Path)
		}
		heads, listed := s3.state()
		assert.Zero(t, heads, "no HEAD, which the writer's role is denied")
		assert.Equal(t, []string{"pfx/uploads/u/", "pfx/uploads/u/"}, listed)
	})
}

// TestStoredListings_AWaiterKeepsItsOwnContext: a check that waits for the
// listing another check is making returns when its own context ends, with
// that context's error (#2270 review). It waited in a sync.Once, bound to
// the context of the check that listed.
func TestStoredListings_AWaiterKeepsItsOwnContext(t *testing.T) {
	block := make(chan struct{})
	s3 := &writeOnlyS3{block: block, sizes: map[string]int64{
		"pfx/uploads/u/shard-0/chunk-3.tar.zst": 100, "pfx/uploads/u/shard-1/chunk-7.tar.zst": 50}}
	p := &Pipeline{config: &PipelineConfig{ResumeMode: true}, resumeIdx: newResumeIndex(recordedState())}
	jobs := chunkJobs()
	first := make(chan error, 1)
	go func() {
		_, err := p.alreadyStored(context.Background(), jobs[0], s3, "bkt", "pfx")
		first <- err
	}()
	require.Eventually(t, func() bool {
		_, listed := s3.state()
		return len(listed) == 1
	}, 5*time.Second, time.Millisecond, "the first check lists the root")

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	waiter := make(chan error, 1)
	go func() {
		_, err := p.alreadyStored(ctx, jobs[1], s3, "bkt", "pfx")
		waiter <- err
	}()
	select {
	case err := <-waiter:
		require.ErrorIs(t, err, context.Canceled, "a check whose context ended returns its context's error")
	case <-time.After(5 * time.Second):
		close(block)
		t.Fatalf("a check waiting for another's listing ignored the end of its own context (then: %v, %v)", <-first, <-waiter)
	}
	close(block)
	require.NoError(t, <-first)
	heads, listed := s3.state()
	assert.Zero(t, heads)
	assert.Equal(t, []string{"pfx/uploads/u/"}, listed)
}

// TestStoredListings_AListingItsContextEndedIsMadeAgain: a listing that
// fails because the context of the check making it ended isn't a failure
// of the listing. It isn't warned of, and isn't kept: the next check lists
// the root again (#2270 review). It was kept, so every check after it fell
// back to a HEAD, which a --write-only writer's role is refused.
func TestStoredListings_AListingItsContextEndedIsMadeAgain(t *testing.T) {
	block := make(chan struct{})
	s3 := &writeOnlyS3{block: block, sizes: map[string]int64{"pfx/uploads/u/shard-0/chunk-3.tar.zst": 100}}
	p := &Pipeline{config: &PipelineConfig{ResumeMode: true}, resumeIdx: newResumeIndex(recordedState())}
	job := chunkJobs()[0]
	ctx, cancel := context.WithCancel(context.Background())
	var err error
	warned := captureStderr(t, func() {
		done := make(chan error, 1)
		go func() {
			_, err := p.alreadyStored(ctx, job, s3, "bkt", "pfx")
			done <- err
		}()
		require.Eventually(t, func() bool {
			_, listed := s3.state()
			return len(listed) == 1
		}, 5*time.Second, time.Millisecond)
		cancel()
		err = <-done
	})
	require.ErrorIs(t, err, context.Canceled)
	assert.Empty(t, warned, "a check whose context ended has nothing to warn of")
	heads, _ := s3.state()
	assert.Zero(t, heads, "nor anything to HEAD")

	close(block)
	got, err := p.alreadyStored(context.Background(), job, s3, "bkt", "pfx")
	require.NoError(t, err, "the next check lists the root again")
	assert.True(t, got)
	heads, listed := s3.state()
	assert.Zero(t, heads)
	assert.Equal(t, []string{"pfx/uploads/u/", "pfx/uploads/u/"}, listed)
}

// TestDirectListRoot_TheUploadsRootOfTheRecordedKey: where this run's key
// doesn't give the root a direct file's recorded key is under, the check
// lists the uploads/<id>/ of the recorded key, as it does a chunk's, and
// HEADs a file whose recorded key has none (#2270 review). It listed the
// file's own directory, one listing for each directory of the upload, each
// under the upload's root.
func TestDirectListRoot_TheUploadsRootOfTheRecordedKey(t *testing.T) {
	p := &Pipeline{config: &PipelineConfig{S3Prefix: "pfx", UploadID: "u"}}
	for _, tc := range []struct{ name, recorded, key, root string }{
		{"this run's key", "pfx/uploads/u/files/d/a", "pfx/uploads/u/files/d/a", "pfx/uploads/u/"},
		{"another root", "q/uploads/u/files/d/a", "q/uploads/u/files/d/a", "q/uploads/u/"},
		{"another upload's root in the file's path", "q/uploads/u/files/uploads/u/a", "q/uploads/u/files/uploads/u/a", "q/uploads/u/"},
		{"no uploads/<id>/", "q/files/d/a", "q/files/d/a", ""},
		{"another ID's", "q/uploads/uu/files/a", "q/uploads/uu/files/a", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.root, p.directListRoot(tc.recorded, tc.key))
		})
	}

	t.Run("a file with no root is HEADed", func(t *testing.T) {
		mode := uint32(0o640)
		s3 := &writeOnlyS3{sizes: map[string]int64{"q/files/a": 1}, readable: true}
		p := &Pipeline{config: &PipelineConfig{ResumeMode: true, S3Prefix: "pfx", UploadID: "u"},
			resumeIdx: newResumeIndex(&manifest.Manifest{Files: []manifest.FileEntry{
				{Path: "/src/a", Size: 1, ModTime: t0, S3Key: "q/files/a", Mode: &mode, ObjectETag: "e"}}})}
		got, err := p.directFileStored(context.Background(), chunking.File{Path: "/src/a", Size: 1, ModTime: t0}, "q/files/a", s3, "bkt")
		require.NoError(t, err)
		assert.True(t, got)
		heads, listed := s3.state()
		assert.Equal(t, 1, heads)
		assert.Empty(t, listed, "a listing of the file's directory alone, one for each, is no cheaper than its HEAD")
	})
}
