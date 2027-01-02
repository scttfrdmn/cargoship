package pipeline

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/chunking"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

var t0 = time.Unix(1_700_000_000, 0).UTC()

// storedState is a partial manifest's stored state: chunk 3 holds a and b,
// chunk 7 holds c.
func storedState() *manifest.Manifest {
	return &manifest.Manifest{
		Files: []manifest.FileEntry{
			{Path: "a", Size: 1, ModTime: t0, ChunkID: 3, S3Key: "uploads/u/shard-0/chunk-3.tar.zst"},
			{Path: "b", Size: 2, ModTime: t0, ChunkID: 3, S3Key: "uploads/u/shard-0/chunk-3.tar.zst"},
			{Path: "c", Size: 3, ModTime: t0, ChunkID: 7, S3Key: "uploads/u/shard-1/chunk-7.tar.zst"},
		},
		Chunks: []manifest.ChunkEntry{
			{ID: 3, S3Key: "uploads/u/shard-0/chunk-3.tar.zst", UploadedAt: t0, CompressedSize: 100},
			{ID: 7, S3Key: "uploads/u/shard-1/chunk-7.tar.zst", UploadedAt: t0, CompressedSize: 50},
		},
	}
}

func files(fs ...chunking.File) []chunking.File { return fs }

// TestResumeIndex_StoredChunkFor pins #904: a chunk is reused only when a stored
// chunk holds exactly the same files, unchanged. A matching chunk ID is irrelevant.
func TestResumeIndex_StoredChunkFor(t *testing.T) {
	ix := newResumeIndex(storedState())
	assert.Equal(t, 8, ix.nextChunkID, "new chunks must be numbered above every stored ID")

	a := chunking.File{Path: "a", Size: 1, ModTime: t0}
	b := chunking.File{Path: "b", Size: 2, ModTime: t0}
	c := chunking.File{Path: "c", Size: 3, ModTime: t0}
	tests := []struct {
		name  string
		files []chunking.File
		want  string
	}{
		{"exact set, any order", files(b, a), "uploads/u/shard-0/chunk-3.tar.zst"},
		{"single-file chunk", files(c), "uploads/u/shard-1/chunk-7.tar.zst"},
		{"subset of a stored chunk", files(a), ""},
		{"superset", files(a, b, c), ""},
		{"spans two stored chunks", files(a, c), ""},
		{"modified mtime", files(a, chunking.File{Path: "b", Size: 2, ModTime: t0.Add(time.Second)}), ""},
		{"modified size", files(a, chunking.File{Path: "b", Size: 9, ModTime: t0}), ""},
		{"unknown file", files(chunking.File{Path: "new", Size: 1, ModTime: t0}), ""},
		{"duplicate entry", files(a, a), ""},
		{"empty", nil, ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			chunk, ok := ix.storedChunkFor(tc.files)
			assert.Equal(t, tc.want != "", ok)
			assert.Equal(t, tc.want, chunk.S3Key)
		})
	}

	var nilIx *resumeIndex
	_, ok := nilIx.storedChunkFor(files(a))
	assert.False(t, ok)
}

func TestResumeIndex_IgnoresUnuploadedChunksAndCountsFileIDs(t *testing.T) {
	m := storedState()
	m.Chunks[1].UploadedAt = time.Time{} // recorded but never confirmed
	m.Files = append(m.Files, manifest.FileEntry{Path: "z", ChunkID: 12, S3Key: "uploads/u/shard-2/chunk-12.tar.zst"})
	ix := newResumeIndex(m)
	_, ok := ix.storedChunkFor(files(chunking.File{Path: "c", Size: 3, ModTime: t0}))
	assert.False(t, ok, "a chunk without UploadedAt is not stored")
	assert.Equal(t, 13, ix.nextChunkID, "file entries' chunk IDs count too")
}

type fakeHead struct {
	size int64
	err  error
	keys []string
}

func (f *fakeHead) HeadObject(_ context.Context, in *s3.HeadObjectInput, _ ...func(*s3.Options)) (*s3.HeadObjectOutput, error) {
	f.keys = append(f.keys, aws.ToString(in.Key))
	if f.err != nil {
		return nil, f.err
	}
	return &s3.HeadObjectOutput{ContentLength: aws.Int64(f.size), ETag: aws.String(`"e"`)}, nil // #3170: S3 gives one
}

func TestAlreadyStored(t *testing.T) {
	const key = "pfx/uploads/u/shard-0/chunk-3.tar.zst"
	job := &Job{S3Key: "uploads/u/shard-2/chunk-9.tar.zst", Chunk: chunking.Chunk{ID: 3, Files: files(
		chunking.File{Path: "a", Size: 1, ModTime: t0}, chunking.File{Path: "b", Size: 2, ModTime: t0})}}
	other := &Job{Chunk: chunking.Chunk{ID: 3, Files: files(chunking.File{Path: "a", Size: 1, ModTime: t0})}}

	// #2201: the check runs on every resume. A chunk's recorded size is
	// checked only when its writer recorded the bytes it wrote (format 2.1+,
	// with a checksum or frames: manifest.StoredChunkSize); before #445 it was
	// an estimate, which no object matches. #2270: in a listing of the
	// upload's root.
	tests := []struct {
		name     string
		resume   bool
		state    func() *manifest.Manifest
		job      *Job
		s3       *writeOnlyS3
		noClient bool
		want     bool
		wantErr  bool
	}{
		{name: "not resuming", job: job, s3: &writeOnlyS3{}},
		{name: "matching files, object present", resume: true, state: recordedState, job: job, s3: &writeOnlyS3{sizes: map[string]int64{key: 100}}, want: true},
		{name: "matching files, no client to check", resume: true, state: recordedState, job: job, s3: &writeOnlyS3{sizes: map[string]int64{key: 100}}, noClient: true},
		{name: "same chunk ID, different files", resume: true, state: recordedState, job: other, s3: &writeOnlyS3{sizes: map[string]int64{key: 100}}},
		{name: "wrong size", resume: true, state: recordedState, job: job, s3: &writeOnlyS3{sizes: map[string]int64{key: 7}}},
		{name: "size an estimate, any size", resume: true, state: storedState, job: job, s3: &writeOnlyS3{sizes: map[string]int64{key: 7}}, want: true},
		{name: "object gone", resume: true, state: recordedState, job: job, s3: &writeOnlyS3{}},
		{name: "object gone, size an estimate", resume: true, state: storedState, job: job, s3: &writeOnlyS3{}},
		{name: "only the job's own key stored", resume: true, state: recordedState, job: job,
			s3: &writeOnlyS3{sizes: map[string]int64{"pfx/" + job.S3Key: 100}}},
		{name: "listing fails", resume: true, state: recordedState, job: job, s3: &writeOnlyS3{listErr: errors.New("boom")}, wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			p := &Pipeline{config: &PipelineConfig{ResumeMode: tc.resume}}
			if tc.resume {
				p.resumeIdx = quickRelists(newResumeIndex(tc.state()))
			}
			var client storedObjectsAPI = tc.s3
			if tc.noClient {
				client = nil
			}
			got, err := p.alreadyStored(context.Background(), tc.job, client, "bkt", "pfx")
			if tc.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
			if tc.resume && tc.job == job && !tc.noClient {
				_, listed := tc.s3.state()
				assert.Equal(t, []string{"pfx/uploads/u/"}, listed,
					"one listing of the root the STORED chunk's object is under, not the job's own key")
			}
		})
	}
}

func TestRefuseCompletedResume(t *testing.T) {
	ctx := context.Background()
	require.NoError(t, refuseCompletedResume(ctx, &fakeHead{err: &types.NotFound{}}, "b", "p", "u"))

	err := refuseCompletedResume(ctx, &fakeHead{}, "b", "p", "u")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "already completed")
	assert.Contains(t, err.Error(), "p/uploads/u/manifest.json.gz")

	err = refuseCompletedResume(ctx, &fakeHead{err: errors.New("AccessDenied")}, "b", "p", "u")
	require.Error(t, err)
	assert.True(t, strings.Contains(err.Error(), "s3:ListBucket"), err.Error())
}

// TestRefuseCompletedResume_MarksTheKeptState pins #1756: a resume that finds
// its upload completed marks the local state a killed run left completed, so
// `resume clean --completed` removes it, and says so. A resume that isn't
// stopped, or whose check failed, leaves the state as it is. #1786 review
// round 2: the finding is a CompletedUploadError (ErrUploadCompleted), which a
// command reports and succeeds on; a failed check is no such error.
func TestRefuseCompletedResume_MarksTheKeptState(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name    string
		head    *fakeHead
		refused bool
		marked  bool
	}{
		{name: "final manifest stored", head: &fakeHead{}, refused: true, marked: true},
		{name: "no final manifest", head: &fakeHead{err: &types.NotFound{}}},
		{name: "check denied", head: &fakeHead{err: errors.New("AccessDenied")}, refused: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id := "refuse-1756-" + strings.ReplaceAll(tc.name, " ", "-")
			require.NoError(t, resume.SaveState(&resume.UploadState{UploadID: id, StartTime: time.Now(),
				Settings: &resume.UploadSettings{}}))
			t.Cleanup(func() { _ = resume.RemoveStateAsAsked(id, io.Discard) })

			err := refuseCompletedResume(ctx, tc.head, "b", "p", id)
			if tc.refused {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			st, lerr := resume.LoadState(id)
			require.NoError(t, lerr, "the state is kept")
			assert.Equal(t, tc.marked, st.IsComplete())
			var done *CompletedUploadError
			assert.Equal(t, tc.marked, errors.As(err, &done), "only a stored manifest is a completed upload")
			assert.Equal(t, tc.marked, errors.Is(err, ErrUploadCompleted))
			if tc.marked {
				assert.Contains(t, done.Note, "`cargoship resume clean --completed` removes it")
				assert.NoError(t, done.MarkErr)
				assert.Equal(t, "p/uploads/"+id+"/manifest.json.gz", done.Key)
			} else if err != nil {
				assert.NotContains(t, err.Error(), "clean --completed")
			}
		})
	}

	// With no state on this machine the finding says nothing of one.
	err := refuseCompletedResume(ctx, &fakeHead{}, "b", "p", "refuse-1756-none")
	var done *CompletedUploadError
	require.ErrorAs(t, err, &done)
	assert.Empty(t, done.Note)
	assert.NoError(t, done.MarkErr)
	assert.NotContains(t, err.Error(), "resume state")
	assert.False(t, resume.StateExists("refuse-1756-none"))
}
