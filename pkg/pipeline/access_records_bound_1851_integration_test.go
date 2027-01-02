//go:build integration

package pipeline

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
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

// boundUpload is an --auto-tier upload, in several 1 MiB chunks, of files
// last read 400 days ago, which the #1851 tests interrupt and resume.
type boundUpload struct {
	f        *modeFixture
	src      string
	entries  []os.DirEntry
	prefix   string
	uploadID string
	old      time.Time
	base     PipelineConfig
	removed  bool // a stored file was removed from src (removeStored)
}

func newBoundUpload(t *testing.T, files int) *boundUpload {
	t.Helper()
	u := &boundUpload{f: newModeFixture(t), src: t.TempDir(), old: time.Now().Add(-400 * 24 * time.Hour)}
	writePrefixedFiles(t, u.src, "a", files, 40*1024)
	var err error
	u.entries, err = os.ReadDir(u.src)
	require.NoError(t, err)
	require.Len(t, u.entries, files)
	for _, e := range u.entries {
		require.NoError(t, os.Chtimes(filepath.Join(u.src, e.Name()), u.old, u.old))
	}
	u.prefix = fmt.Sprintf("resume-atimes-bound-%d", time.Now().UnixNano())
	u.uploadID = fmt.Sprintf("u-%d", time.Now().UnixNano())
	t.Cleanup(func() { _ = resume.RemoveStateAsAsked(u.uploadID, io.Discard) })
	u.base = PipelineConfig{
		ScannerWorkers: 2, ArchiverWorkers: 2, UploaderWorkers: 2,
		S3Bucket: u.f.bucket, S3Prefix: u.prefix, S3Region: u.f.region,
		UseRealS3: true, S3PartSize: 5 * 1024 * 1024, UploadID: u.uploadID,
		EnableManifest: true, EnablePartialManifest: true, CleanupOnFailure: true,
		PartialManifestSaveInterval: time.Hour, LocalStateSaveInterval: time.Hour,
		SourcePath: u.src, FileChecksums: true,
		ChunkingConfig: &chunking.ChunkingConfig{
			Workers: 2, AvailableMemory: 1 << 30,
			TargetChunkSize: 1 << 20, MinChunkSize: 512 << 10, MaxChunkSize: 1 << 20,
		},
		EnableMultiPrefix: true, ShardCount: 4, WorkersPerPrefix: 2,
		S3StorageClass: string(types.StorageClassStandard), TierSelector: autoTierSelector(),
		TierChunkingStrategy: "youngest-file", // the CLI's default
	}
	return u
}

// interrupt runs cfg until ready, then cancels it as SIGINT does in the CLI.
func (u *boundUpload) interrupt(t *testing.T, cfg *PipelineConfig, ready func() bool, msg string) {
	t.Helper()
	p, err := NewPipeline(cfg)
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		_, _ = runClosed(ctx, p, u.src)
	}()
	require.Eventually(t, ready, 30*time.Second, 20*time.Millisecond, msg)
	cancel()
	select {
	case <-finished:
	case <-time.After(30 * time.Second):
		t.Fatal("Run did not return after its context was cancelled")
	}
}

// storedFiles returns the files the upload's partial manifest records as
// stored, by relative path.
func (u *boundUpload) storedFiles() (map[string]bool, error) {
	m, err := manifest.DownloadPartialManifestFromS3(u.f.ctx, u.f.plain, u.f.bucket, u.prefix, u.uploadID)
	if err != nil {
		return nil, err
	}
	stored := map[string]bool{}
	for _, c := range m.Chunks {
		for _, path := range c.FilePaths {
			stored[scanRelPath(u.src, filepath.FromSlash(path))] = true
		}
	}
	return stored, nil
}

// readSince sets every file's access time to now, as reads do: without the
// records, the rule picks STANDARD for every file.
func (u *boundUpload) readSince(t *testing.T) {
	t.Helper()
	now := time.Now()
	for _, e := range u.entries {
		require.NoError(t, os.Chtimes(filepath.Join(u.src, e.Name()), now, u.old))
	}
}

// assertRecordsUnstoredOnly checks that the upload's local resume state
// records the access times of the files stored doesn't hold, and of no other,
// and returns the state.
func (u *boundUpload) assertRecordsUnstoredOnly(t *testing.T, stored map[string]bool) *resume.UploadState {
	t.Helper()
	st, err := resume.LoadState(u.uploadID)
	require.NoError(t, err)
	require.NotNil(t, st.Settings)
	require.NotNil(t, st.Settings.Tier)
	records := st.Settings.Tier.AccessRecords
	var storedRecorded, unstoredMissing []string
	for _, e := range u.entries {
		_, recorded := records[e.Name()]
		switch {
		case stored[e.Name()] && recorded:
			storedRecorded = append(storedRecorded, e.Name())
		case !stored[e.Name()] && !recorded:
			unstoredMissing = append(unstoredMissing, e.Name())
		}
	}
	assert.Empty(t, storedRecorded, "the state records no file the saved partial manifest records as stored")
	assert.Empty(t, unstoredMissing, "and every other file")
	assert.Equal(t, len(u.entries)-len(stored), len(records), "the records")
	return st
}

// assertDeepArchive completes the upload with a resume that loads the
// records st holds, as `cargoship resume` does, and checks that it tiered
// every file it uploaded by them: every object is DEEP_ARCHIVE. A record
// dropped too soon would tier its file STANDARD.
func (u *boundUpload) assertDeepArchive(t *testing.T, st *resume.UploadState) {
	t.Helper()
	cfg := resumeConfig(t, u.base, u.uploadID)
	KeepRecordedAccesses(cfg.TierSelector, st)
	cfg.S3Client = u.f.plain
	p, err := NewPipeline(cfg)
	require.NoError(t, err)
	r, err := runClosed(u.f.ctx, p, u.src)
	require.NoError(t, err)
	require.True(t, r.Success, "errors: %v", r.Errors)
	classes := classesUnder(t, u.f, u.prefix, u.uploadID)
	require.NotEmpty(t, classes)
	for class, total := range classes {
		assert.Equal(t, types.StorageClassDeepArchive, class, "%d objects", total.Objects)
	}
	final, err := manifest.DownloadFromS3(u.f.ctx, u.f.plain, u.f.bucket, u.prefix, u.uploadID)
	require.NoError(t, err)
	if !u.removed {
		assert.Len(t, final.Files, len(u.entries))
		return
	}
	// A file removed since keeps its entry, in the stored chunk the resume
	// left (a finding outside #1851); every other file is recorded.
	recorded := map[string]bool{}
	for _, f := range final.Files {
		recorded[scanRelPath(u.src, filepath.FromSlash(f.Path))] = true
	}
	for _, e := range u.entries {
		assert.True(t, recorded[e.Name()], "the final manifest records %s", e.Name())
	}
}

// interruptFirst runs the upload's first run until it has stored its first
// chunk and saved the partial manifest that records it, and is sending the
// others, then interrupts it. It returns the files that manifest records as
// stored.
func (u *boundUpload) interruptFirst(t *testing.T) map[string]bool {
	t.Helper()
	hold := &holdAfterFirstMatch{next: http.DefaultTransport, marker: "/chunk-"}
	first := u.base
	first.S3Client = u.f.client(hold)
	RequireChunkedUpload(&first)
	partial := manifest.UploadKey(u.prefix, u.uploadID, manifest.PartialManifestFileNameGZ)
	u.interrupt(t, &first, func() bool {
		if hold.heldRequests() == 0 {
			return false
		}
		_, err := u.f.plain.HeadObject(u.f.ctx, &s3.HeadObjectInput{Bucket: aws.String(u.f.bucket), Key: aws.String(partial)})
		return err == nil
	}, "the first run must save a partial manifest and be holding a chunk")
	stored, err := u.storedFiles()
	require.NoError(t, err)
	require.NotEmpty(t, stored, "the partial manifest records the first chunk")
	require.Less(t, len(stored), len(u.entries), "and not the others")
	return stored
}

// TestInterruptedUpload_StateRecordsTheAccessTimesOfUnstoredFilesOnly pins
// #1851 through a real run: an --auto-tier upload interrupted after its first
// chunk is stored and recorded in a saved partial manifest. Its local resume
// state recorded the access time of every file the scan reached, the stored
// ones too, so on a large source it grew without bound. It now records only
// the files the partial manifest doesn't record as stored.
//
// The resume, which loads the records as `cargoship resume` does, then tiers
// every file it uploads by the first run's access times, though each was read
// since.
func TestInterruptedUpload_StateRecordsTheAccessTimesOfUnstoredFilesOnly(t *testing.T) {
	u := newBoundUpload(t, 200)
	stored := u.interruptFirst(t)
	st := u.assertRecordsUnstoredOnly(t, stored)
	u.readSince(t)
	u.assertDeepArchive(t, st)
}

// removeStored removes the first file, by name, that stored holds from the
// source, as a source can change between the runs.
func (u *boundUpload) removeStored(t *testing.T, stored map[string]bool) {
	t.Helper()
	for i, e := range u.entries {
		if stored[e.Name()] {
			require.NoError(t, os.Remove(filepath.Join(u.src, e.Name())))
			u.entries = append(u.entries[:i:i], u.entries[i+1:]...)
			u.removed = true
			return
		}
	}
	t.Fatal("no stored file to remove")
}

// TestResume_KeepsTheStoredClassOfAStoredFileItUploadsAgain pins #1955
// review round 2, F1. A resume uploads more than the files its state records:
// it chunks the whole source again, and skips a stored chunk only when one of
// its own chunks holds exactly that chunk's files (storedChunkFor). Once the
// source changed, here by one stored file removed, the other files of that
// chunk are uploaded again, and #1851 dropped their records. Under
// youngest-file they were then tiered by their access times now, which the
// read since refreshed, so they went to STANDARD. Each now takes the class
// its stored chunk is in, as tier-aware's #1516 did. Under youngest-file a
// chunk's class is its warmest file's, so that class is never colder than
// the file's own, unless a lifecycle rule has moved the chunk since.
func TestResume_KeepsTheStoredClassOfAStoredFileItUploadsAgain(t *testing.T) {
	for _, strategy := range []string{"youngest-file", "tier-aware"} {
		t.Run(strategy, func(t *testing.T) {
			u := newBoundUpload(t, 200)
			u.base.TierChunkingStrategy = strategy
			stored := u.interruptFirst(t)
			st := u.assertRecordsUnstoredOnly(t, stored)
			u.removeStored(t, stored)
			u.readSince(t)
			u.assertDeepArchive(t, st)
		})
	}
}

// TestResumeChain_StateRecordsTheAccessTimesOfUnstoredFilesOnly pins #1851's
// bound across a chain of resumes. A resumed run continues its upload's state
// (#1722), and a state save merges the run's records over the state's
// (#1729 review F1). Merged back, every record the first run made stayed,
// and the resume's scan made the rest again, the files it skips as stored
// too: the resume's state recorded the files its own chunks store, so each
// resume of a large source grew it back to the whole source. Here the resume
// is interrupted once it has stored a chunk of its own and saved the partial
// manifest that records it, and its state records only the files that
// manifest doesn't record as stored. The resume after it, tiered by those
// records, still stores every file DEEP_ARCHIVE.
func TestResumeChain_StateRecordsTheAccessTimesOfUnstoredFilesOnly(t *testing.T) {
	u := newBoundUpload(t, 640) // chunks for each run to store, and more
	first := u.interruptFirst(t)
	st := u.assertRecordsUnstoredOnly(t, first)
	u.readSince(t)

	hold := &holdAfterFirstMatch{next: http.DefaultTransport, marker: "/chunk-"}
	cfg := resumeConfig(t, u.base, u.uploadID)
	KeepRecordedAccesses(cfg.TierSelector, st)
	cfg.S3Client = u.f.client(hold)
	cfg.PartialManifestSaveInterval = 50 * time.Millisecond
	u.interrupt(t, cfg, func() bool {
		stored, err := u.storedFiles()
		return err == nil && len(stored) > len(first) && hold.heldRequests() > 0
	}, "the resume must store a chunk of its own, save a partial manifest that records it, and be holding a chunk")
	second, err := u.storedFiles()
	require.NoError(t, err)
	require.Greater(t, len(second), len(first), "the resume's partial manifest records its own chunk")
	require.Less(t, len(second), len(u.entries), "and not every file")
	for rel := range first {
		require.True(t, second[rel], "and the first run's: %s", rel)
	}
	st = u.assertRecordsUnstoredOnly(t, second)
	u.assertDeepArchive(t, st)
}
