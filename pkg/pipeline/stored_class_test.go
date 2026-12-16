package pipeline

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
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
// class is STANDARD, and Result sums its jobs' (#1497), the bytes S3 stores
// of them too (#1702).
func TestJob_StoredByClass(t *testing.T) {
	a, b := &Job{}, &Job{}
	var wg sync.WaitGroup
	for range 10 { // a direct job's files finish concurrently
		wg.Add(1)
		go func() {
			defer wg.Done()
			a.addStored(types.StorageClassGlacier, 5, 2, 1)
		}()
	}
	wg.Wait()
	a.addStored("", 7, 3, 1)
	b.addStored(types.StorageClassGlacier, 1, 1, 1)
	b.addStored(types.StorageClassDeepArchive, 2, 2, 1)

	var r Result
	r.addStoredByClass(a)
	r.addStoredByClass(b)
	r.addStoredByClass(&Job{}) // stored nothing: no entry
	assert.Equal(t, map[types.StorageClass]ClassTotal{
		types.StorageClassGlacier:     {Bytes: 51, Stored: 21, Objects: 11},
		types.StorageClassStandard:    {Bytes: 7, Stored: 3, Objects: 1},
		types.StorageClassDeepArchive: {Bytes: 2, Stored: 2, Objects: 1},
	}, r.StoredByClass)
	assert.Equal(t, int64(26), r.StoredBytes(), "what S3 stores in every class")

	assert.Nil(t, (&Result{}).StoredByClass, "a run that stored nothing has no classes")
}

// TestJob_StoredChunkBytes: an uploaded chunk is stored as the archive bytes
// its upload read (#1702), and as its archived size when none were counted.
func TestJob_StoredChunkBytes(t *testing.T) {
	j := &Job{Archive: io.NopCloser(strings.NewReader("0123456789")), ArchiveSize: 40}
	stored, estimated := j.storedChunkBytes()
	assert.Equal(t, int64(40), stored, "no bytes read: the archived size")
	assert.True(t, estimated, "which isn't what S3 stores (#2094 review)")

	j.trackArchiveReads()
	_, err := io.Copy(io.Discard, j.Archive)
	require.NoError(t, err)
	stored, estimated = j.storedChunkBytes()
	assert.Equal(t, int64(10), stored, "the bytes the upload read, which are the object")
	assert.False(t, estimated)
}

// TestPipeline_ResumedChunkBytes: a chunk a resume finds stored is priced at
// its object's size where its manifest entry records the bytes written
// (manifest.StoredChunkSize), else at its files' bytes (#1702), which are an
// estimate (#2094 review). Under --auto-tier its size is the listing's, which
// the resume makes for its class.
func TestPipeline_ResumedChunkBytes(t *testing.T) {
	a := chunking.File{Path: "a", Size: 1, ModTime: t0}
	b := chunking.File{Path: "b", Size: 2, ModTime: t0}
	c := chunking.File{Path: "c", Size: 3, ModTime: t0}
	state := func(version string) *manifest.Manifest {
		m := storedState()
		m.Version = version
		m.Chunks[0].Checksum = "sha256:00" // chunk 3 proves its size; chunk 7 doesn't
		return m
	}
	// forged is a 2.1 state whose chunk 3 records frames that don't sum to
	// its size, as a partial manifest edited to price it low (#2094 review).
	forged := func() *manifest.Manifest {
		m := state("2.1")
		m.Chunks[0].Checksum = ""
		m.Chunks[0].CompressedSize = 1
		m.Chunks[0].Frames = []manifest.FrameEntry{{CompressedSize: 60}, {CompressedOffset: 60, CompressedSize: 40}}
		return m
	}
	framed := func() *manifest.Manifest {
		m := forged()
		m.Chunks[0].CompressedSize = 100
		return m
	}
	listed := func(m *manifest.Manifest, objects ...types.Object) *Pipeline {
		return &Pipeline{config: &PipelineConfig{S3Client: &fakeClassLister{pages: [][]types.Object{objects}}, S3Bucket: "b",
			S3Prefix: "p", UploadID: "u", TierSelector: NewStorageTierSelector(true, types.StorageClassStandard), Quiet: true},
			resumeIdx: newResumeIndex(m)}
	}
	chunk3 := types.Object{Key: aws.String("p/uploads/u/shard-0/chunk-3.tar.zst"), Size: aws.Int64(77),
		StorageClass: types.ObjectStorageClassStandardIa}
	tests := []struct {
		name      string
		p         *Pipeline
		files     []chunking.File
		want      int64
		estimated bool
	}{
		{"2.1, its size proven", &Pipeline{resumeIdx: newResumeIndex(state("2.1"))}, files(a, b), 100, false},
		{"2.1, its frames sum to its size", &Pipeline{resumeIdx: newResumeIndex(framed())}, files(a, b), 100, false},
		{"2.1, its frames don't sum to its size", &Pipeline{resumeIdx: newResumeIndex(forged())}, files(a, b), 3, true},
		{"2.1, no checksum or frames", &Pipeline{resumeIdx: newResumeIndex(state("2.1"))}, files(c), 3, true},
		{"before 2.1", &Pipeline{resumeIdx: newResumeIndex(state("2.0"))}, files(a, b), 3, true},
		{"--auto-tier: the listing's size", listed(forged(), chunk3), files(a, b), 77, false},
		{"--auto-tier, the listing doesn't show it", listed(state("2.1")), files(a, b), 100, false},
		{"no stored chunk holds them", &Pipeline{resumeIdx: newResumeIndex(state("2.1"))}, files(a), 1, true},
		{"not a resume", &Pipeline{}, files(a, b), 3, true},
		{"no pipeline", nil, files(a, b), 3, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var size int64
			for _, f := range tc.files {
				size += f.Size
			}
			job := &Job{Chunk: chunking.Chunk{Files: tc.files, TotalSize: size}}
			stored, estimated := tc.p.resumedChunkBytes(context.Background(), job, &S3UploaderConfig{Prefix: "p"})
			assert.Equal(t, tc.want, stored)
			assert.Equal(t, tc.estimated, estimated, "an estimate")
		})
	}
}

// TestReplacedObjects_StoredBytes pins #2094's review: a stored chunk a
// resume left out of its manifest, and couldn't delete, is counted at its
// object's size where its entry proves it, else at its files' bytes, an
// estimate; a direct file's copy at its size. Under --auto-tier the listing
// the resume makes for the classes gives the size. Result.Undeleted carries
// both, and any estimate.
func TestReplacedObjects_StoredBytes(t *testing.T) {
	m := storedState() // chunk 3 holds a and b, 3 B; chunk 7 holds c, 3 B
	m.Version = "2.1"
	m.Chunks[0].Checksum = "sha256:00" // chunk 3 proves its 100 B
	p := &Pipeline{config: &PipelineConfig{S3Prefix: "p"}, resumeIdx: newResumeIndex(m), replacedChunks: m.Chunks,
		replacedFiles: []manifest.FileEntry{{Path: "/src/gone", Size: 9, S3Key: "p/uploads/u/files/gone"}}}
	const chunk7 = "p/uploads/u/shard-1/chunk-7.tar.zst"
	got := map[string]ClassTotal{}
	for key, o := range p.replacedObjects() {
		got[key] = o.total()
	}
	assert.Equal(t, map[string]ClassTotal{
		"p/uploads/u/shard-0/chunk-3.tar.zst": {Bytes: 3, Stored: 100, Objects: 1},
		chunk7:                                {Bytes: 3, Stored: 3, Objects: 1, Estimated: true},
		"p/uploads/u/files/gone":              {Bytes: 9, Stored: 9, Objects: 1},
	}, got)

	p.config = &PipelineConfig{S3Client: &fakeClassLister{pages: [][]types.Object{{{Key: aws.String(chunk7), Size: aws.Int64(2),
		StorageClass: types.ObjectStorageClassGlacierIr}}}}, S3Bucket: "b", S3Prefix: "p", UploadID: "u",
		TierSelector: NewStorageTierSelector(true, types.StorageClassStandard), Quiet: true}
	p.noteUndeleted(context.Background(), p.replacedObjects()[chunk7])
	assert.Equal(t, map[types.StorageClass]ClassTotal{types.StorageClassGlacierIr: {Bytes: 3, Stored: 2, Objects: 1}}, p.undeleted,
		"--auto-tier: the listing's size")

	p.undeleted = map[types.StorageClass]ClassTotal{
		types.StorageClassStandard:  {Bytes: 3, Stored: 100, Objects: 1},
		types.StorageClassGlacierIr: {Bytes: 5, Stored: 5, Estimated: true}, // an open upload's parts
	}
	var r Result
	p.addUndeleted(&r)
	assert.Equal(t, ClassTotal{Bytes: 8, Stored: 105, Objects: 1, Estimated: true}, r.Undeleted)
	assert.Equal(t, p.undeleted, r.StoredByClass)
}

// TestResult_StoredBytesIsZeroWithAnEstimate pins #2094's review: a class
// whose Stored includes an estimate gives the run no stored size, so the
// budget records it on its raw bytes, which reconcile then measures, rather
// than as measured, whose excess over the listing reconcile books deleted.
func TestResult_StoredBytesIsZeroWithAnEstimate(t *testing.T) {
	r := Result{StoredByClass: map[types.StorageClass]ClassTotal{
		types.StorageClassStandard:  {Bytes: 10, Stored: 4, Objects: 1},
		types.StorageClassGlacierIr: {Bytes: 20, Stored: 20, Objects: 1, Estimated: true},
	}}
	assert.Zero(t, r.StoredBytes())
	delete(r.StoredByClass, types.StorageClassGlacierIr)
	assert.Equal(t, int64(4), r.StoredBytes())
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

// TestStoredTier_UnderEachStrategy pins the scan's half of #1955 review round
// 2, F1: a file the resumed upload stored, unchanged since, takes the class
// its stored chunk is in under tier-aware (#1516) and, with no record of its
// first run's access time, under youngest-file too. Under youngest-file a file
// with a record is tiered by it, its own tier: its stored chunk's class is its
// warmest file's.
func TestStoredTier_UnderEachStrategy(t *testing.T) {
	ctx := context.Background()
	sel := &StorageTierSelector{Enabled: true, DefaultClass: types.StorageClassStandard, HotDays: 30, ColdDays: 90, ArchiveDays: 180}
	for _, tc := range []struct {
		name     string
		strategy string
		recorded bool
		changed  bool
		want     types.StorageClass
	}{
		{"tier-aware", "tier-aware", false, false, types.StorageClassDeepArchive},
		{"tier-aware, with a record", "tier-aware", true, false, types.StorageClassDeepArchive},
		{"youngest-file", "youngest-file", false, false, types.StorageClassDeepArchive},
		{"youngest-file, with a record", "youngest-file", true, false, ""},
		{"no strategy set", "", false, false, types.StorageClassDeepArchive},
		{"youngest-file, changed since", "youngest-file", false, true, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lister := &fakeClassLister{pages: [][]types.Object{
				{{Key: aws.String("p/uploads/u/shard-0/chunk-0.tar.zst"), StorageClass: types.ObjectStorageClassDeepArchive}},
			}}
			p, f := resumedPipeline(lister, sel)
			s := &ScannerStage{config: &ScannerConfig{TierSelector: sel, TierChunkingStrategy: tc.strategy}, pipeline: p}
			if tc.changed {
				f.ModTime = f.ModTime.Add(time.Second)
			}
			class, ok := s.storedTier(ctx, f.Path, f.Size, f.ModTime, scannedID(f), tc.recorded)
			assert.Equal(t, tc.want, class)
			assert.Equal(t, tc.want != "", ok)
		})
	}
}

// TestYoungestFileScan_TiersARecordedStoredFileByItsRecord is the scan's
// side of TestStoredTier_UnderEachStrategy: a file the resumed upload stored
// in a chunk that went to STANDARD_IA, by a warmer file of it, and that a
// record says was last read 400 days ago. A youngest-file resume's scan tiers
// it by the record, its own tier, and gives it no stored class. Without the
// record it takes the stored class.
func TestYoungestFileScan_TiersARecordedStoredFileByItsRecord(t *testing.T) {
	root := t.TempDir()
	file := filepath.Join(root, "a.dat")
	old := time.Now().Add(-400 * 24 * time.Hour)
	require.NoError(t, os.WriteFile(file, []byte("cargoship-test resume-1955 a.dat"), 0o600))
	require.NoError(t, os.Chtimes(file, old, old))
	info, err := os.Stat(file)
	require.NoError(t, err)
	records := firstScan(t, root, NewStorageTierSelector(true, types.StorageClassStandard))
	require.Contains(t, records, "a.dat")

	for _, tc := range []struct {
		name     string
		recorded bool
		want     string
	}{
		{"recorded", true, ""},
		{"not recorded", false, string(types.StorageClassStandardIa)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sel := NewStorageTierSelector(true, types.StorageClassStandard)
			if tc.recorded {
				sel.RecordedAccessTimes, sel.RecordedSince = RecordedAccessesFrom(records), time.Now()
			}
			m := &manifest.Manifest{
				Chunks: []manifest.ChunkEntry{{ID: 0, S3Key: "uploads/u/shard-0/chunk-0.tar.zst"}},
				Files: []manifest.FileEntry{{Path: filepath.ToSlash(file), Size: info.Size(), ModTime: info.ModTime(),
					S3Key: "uploads/u/shard-0/chunk-0.tar.zst"}},
			}
			lister := &fakeClassLister{pages: [][]types.Object{
				{{Key: aws.String("p/uploads/u/shard-0/chunk-0.tar.zst"), StorageClass: types.ObjectStorageClassStandardIa}},
			}}
			p := &Pipeline{config: &PipelineConfig{S3Client: lister, S3Bucket: "b", S3Prefix: "p", UploadID: "u",
				TierSelector: sel, Quiet: true}, resumeIdx: newResumeIndex(m)}
			out := make(chan *Job, 10)
			s, err := NewScannerStage(&ScannerConfig{RootPath: root, Workers: 1,
				TierSelector: sel, TierChunkingStrategy: "youngest-file"}, out, p)
			require.NoError(t, err)
			require.NoError(t, s.Start(context.Background()))
			var got []string
			for job := range out {
				for _, f := range job.Chunk.Files {
					got = append(got, f.Metadata[chunking.StoredTierKey])
				}
			}
			require.NoError(t, s.Stop())
			require.NoError(t, s.Error())
			assert.Equal(t, []string{tc.want}, got)
		})
	}
}

// TestDirectStoreFile_SkippedFileReportsItsStoredClass: a direct file a resume
// skips reports the class StoredClass gives it, not the class this run picks.
func TestDirectStoreFile_SkippedFileReportsItsStoredClass(t *testing.T) {
	stage := &DirectUploaderStage{config: &DirectUploaderConfig{
		Prefix: "p", UploadID: "u", SourcePath: "/src",
		Stored: func(context.Context, chunking.File, string) (bool, error) { return true, nil },
		StoredClass: func(_ context.Context, f chunking.File, key string, rule types.StorageClass) types.StorageClass {
			require.Equal(t, "/src/a", f.Path, "the file skipped")
			require.Equal(t, "p/uploads/u/files/a", key)
			require.Equal(t, types.StorageClassStandard, rule)
			return types.StorageClassDeepArchive
		},
	}}
	got, _, err := stage.storeFile(context.Background(), chunking.File{Path: "/src/a", Size: 3}, types.StorageClassStandard)
	require.NoError(t, err)
	assert.Equal(t, types.StorageClassDeepArchive, got)
}
