package pipeline

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/chunking"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// recordingPipeline is the pipeline of an --auto-tier first run that keeps a
// local resume state and saves partial manifests, with the multi-prefix
// uploader, over a source at root. It has recorded the access times of a.dat,
// b.dat, d/c.dat and big.dat.
func recordingPipeline(t *testing.T, root string) *Pipeline {
	t.Helper()
	cfg := &PipelineConfig{UploadID: fmt.Sprintf("u1851-%d", time.Now().UnixNano()), S3Bucket: "b",
		SourcePath: root, UseRealS3: true, EnablePartialManifest: true,
		TierSelector: &StorageTierSelector{Enabled: true, HotDays: 30, ColdDays: 90, ArchiveDays: 180}}
	t.Cleanup(func() { _ = resume.RemoveStateAsAsked(cfg.UploadID, io.Discard) })
	p := &Pipeline{config: cfg, uploadState: NewUploadState(cfg), progress: &ProgressTracker{},
		manifestBuilder: struct{}{}, multiPrefixUploader: &S3MultiPrefixUploaderStage{}, scanRoot: root}
	st := scanStat{id: "1:2", size: 10, mtime: time.Unix(1_500_000_000, 0)}
	for _, rel := range []string{"a.dat", "b.dat", "d/c.dat", "big.dat"} {
		p.recordAccessTime(rel, time.Unix(1_600_000_000, 0), st)
	}
	return p
}

// storedJob is a stored chunk of the files at rels under root. A rel with a
// "#" suffix is one part of two of a split file.
func storedJob(root string, rels ...string) *Job {
	var files []chunking.File
	for _, rel := range rels {
		f := chunking.File{}
		if name, ok := strings.CutSuffix(rel, "#"); ok {
			rel, f.TotalParts = name, 2
		}
		f.Path = filepath.ToSlash(filepath.Join(root, filepath.FromSlash(rel)))
		files = append(files, f)
	}
	return &Job{Chunk: chunking.Chunk{Files: files, FileCount: len(files)}}
}

// savedRecords saves p's local resume state and returns the files it records
// access times for.
func savedRecords(t *testing.T, p *Pipeline) []string {
	t.Helper()
	require.NoError(t, p.saveLocalState())
	st, err := resume.LoadState(p.config.UploadID)
	require.NoError(t, err)
	require.NotNil(t, st.Settings)
	require.NotNil(t, st.Settings.Tier)
	var rels []string
	for rel := range st.Settings.Tier.AccessRecords {
		rels = append(rels, rel)
	}
	slices.Sort(rels)
	return rels
}

// save is one partial-manifest save of p, as savePartialManifest settles it:
// sent, whether its request went out, and saved, whether S3 stored it.
func save(p *Pipeline, sent, saved bool) {
	p.settleStoredUnsaved(p.takeStoredUnsaved(), sent, saved)
}

// TestPartialManifestSave_DropsTheAccessRecordsOfStoredFiles pins #1851: the
// local resume state recorded the access time of every file the scan reached,
// and every save wrote them all, so a source of 10M files rewrote some 800 MB
// every 30 s. A record goes once a partial manifest that records its file is
// stored. left is what the next save would take.
func TestPartialManifestSave_DropsTheAccessRecordsOfStoredFiles(t *testing.T) {
	all := []string{"a.dat", "b.dat", "big.dat", "d/c.dat"}
	for _, tc := range []struct {
		name        string
		run         func(p *Pipeline, root string)
		wants, left []string
	}{
		{"stored and saved", func(p *Pipeline, root string) {
			p.noteStored(storedJob(root, "a.dat", "d/c.dat"))
			save(p, true, true)
		}, []string{"b.dat", "big.dat"}, nil},
		{"stored, not yet saved", func(p *Pipeline, root string) {
			p.noteStored(storedJob(root, "a.dat"))
		}, all, []string{"a.dat"}},
		{"stored after the save took the others", func(p *Pipeline, root string) {
			p.noteStored(storedJob(root, "a.dat"))
			stored := p.takeStoredUnsaved()
			p.noteStored(storedJob(root, "b.dat"))
			p.settleStoredUnsaved(stored, true, true)
		}, []string{"b.dat", "big.dat", "d/c.dat"}, []string{"b.dat"}},
		{"the save failed before sending, and the next one stored them", func(p *Pipeline, root string) {
			p.noteStored(storedJob(root, "a.dat"))
			save(p, false, false)
			p.noteStored(storedJob(root, "b.dat"))
			save(p, true, true)
		}, []string{"big.dat", "d/c.dat"}, nil},
		{"the save failed after sending: S3 may store it after the next", func(p *Pipeline, root string) {
			p.noteStored(storedJob(root, "a.dat"))
			save(p, true, true)
			p.noteStored(storedJob(root, "b.dat"))
			save(p, true, false)
			p.noteStored(storedJob(root, "d/c.dat"))
			save(p, true, true)
		}, []string{"b.dat", "big.dat", "d/c.dat"}, nil},
		{"nothing is noted once a save may land late", func(p *Pipeline, root string) {
			p.noteStored(storedJob(root, "b.dat"))
			save(p, true, false)
			p.noteStored(storedJob(root, "d/c.dat"))
		}, all, nil},
		{"a split file", func(p *Pipeline, root string) {
			p.noteStored(storedJob(root, "big.dat#", "a.dat"))
			save(p, true, true)
		}, []string{"b.dat", "big.dat", "d/c.dat"}, nil},
		{"every file", func(p *Pipeline, root string) {
			p.noteStored(storedJob(root, all...))
			save(p, true, true)
			p.noteStored(storedJob(root, "big.dat"))
			save(p, true, true)
		}, nil, nil},
		{"a file outside the source", func(p *Pipeline, root string) {
			p.noteStored(storedJob(filepath.Dir(root), "a.dat"))
			save(p, true, true)
		}, all, nil},
		{"the single-prefix uploader, whose chunks no partial manifest records", func(p *Pipeline, root string) {
			p.multiPrefixUploader = nil
			p.noteStored(storedJob(root, "a.dat"))
		}, all, nil},
		{"the direct uploader", func(p *Pipeline, root string) {
			p.multiPrefixUploader, p.directUploader = nil, &DirectUploaderStage{}
			p.noteStored(storedJob(root, "a.dat"))
			save(p, true, true)
		}, []string{"b.dat", "big.dat", "d/c.dat"}, nil},
		{"no partial manifests", func(p *Pipeline, root string) {
			p.config.EnablePartialManifest = false
			p.noteStored(storedJob(root, "a.dat"))
		}, all, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := filepath.Join(t.TempDir(), "src")
			p := recordingPipeline(t, root)
			require.Equal(t, all, savedRecords(t, p))
			tc.run(p, root)
			assert.Equal(t, tc.wants, savedRecords(t, p))
			assert.Equal(t, tc.left, p.storedUnsaved)
		})
	}
}

// TestSavePartialManifest_DropsTheRecordsOnceS3StoresIt is #1851 through
// savePartialManifest: the records of the files noted as stored go when S3
// stores the snapshot, and stay when it refuses it. A refused request can
// still be stored after a later save (periodicSave), so no later save drops
// any.
func TestSavePartialManifest_DropsTheRecordsOnceS3StoresIt(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		wants  []string
	}{
		{"stored", http.StatusOK, []string{"b.dat", "big.dat", "d/c.dat"}},
		{"refused", http.StatusForbidden, []string{"a.dat", "b.dat", "big.dat", "d/c.dat"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				w.Header().Set("ETag", `"cargoship-test"`)
				w.WriteHeader(tc.status)
			}))
			t.Cleanup(srv.Close)
			root := filepath.Join(t.TempDir(), "src")
			p := recordingPipeline(t, root)
			p.config.S3Prefix = "p"
			p.config.S3Client = s3.New(s3.Options{
				Region: "us-east-1", BaseEndpoint: aws.String(srv.URL), UsePathStyle: true, RetryMaxAttempts: 1,
				Credentials: credentials.NewStaticCredentialsProvider("test", "test", ""),
			})
			builder, err := manifest.NewBuilder(p.config.UploadID, root, "b", "p", "us-east-1")
			require.NoError(t, err)
			path := filepath.ToSlash(filepath.Join(root, "a.dat"))
			builder.AddFileBatch([]manifest.FileEntry{{Path: path, Size: 10, ChunkID: 0, ShardID: -1}})
			builder.AddChunk(manifest.ChunkEntry{ID: 0, S3Key: "p/uploads/u/shard-0/chunk-0.tar.zst", FileCount: 1, FilePaths: []string{path}})
			p.manifestBuilder = builder
			p.noteStored(storedJob(root, "a.dat"))

			err = p.savePartialManifest(context.Background())
			assert.Equal(t, tc.status != http.StatusOK, err != nil, "error: %v", err)
			assert.Equal(t, tc.wants, savedRecords(t, p))
			assert.Equal(t, tc.status != http.StatusOK, p.saveUnsure, "a refused save may land late")
			assert.Empty(t, p.storedUnsaved)
		})
	}
}

// TestResumedRunState_DropsTheRecordsOfTheFilesItStores is #1851 over #1729
// review F1, under which a state save merges the run's records over the ones
// its state holds: a resumed run continues its upload's state (#1722), which
// records the files an earlier run hadn't stored, and its scan makes their
// records again only as it goes. A record a partial-manifest save drops has
// to leave the state's records as well. Merged back, every record an earlier
// run made stayed, and the scan's made the rest again, so a chain of resumes
// recorded the whole source again. The state still records the files this
// run's scan hasn't reached (x.dat).
func TestResumedRunState_DropsTheRecordsOfTheFilesItStores(t *testing.T) {
	root := filepath.Join(t.TempDir(), "src")
	p := recordingPipeline(t, root)
	state := p.uploadState.(*resume.UploadState)
	r := RecordedAccess{AccessTime: time.Unix(1_600_000_000, 0), ModTime: time.Unix(1_500_000_000, 0), Size: 10, ID: "1:3"}
	state.Settings.Tier.AccessRecords = map[string]string{"a.dat": r.String(), "b.dat": r.String(), "x.dat": r.String()}
	p.accessRecords = nil
	st := scanStat{id: "1:2", size: 10, mtime: time.Unix(1_500_000_000, 0)}
	p.recordAccessTime("a.dat", time.Unix(1_600_000_000, 0), st)
	p.recordAccessTime("b.dat", time.Unix(1_600_000_000, 0), st)

	p.noteStored(storedJob(root, "a.dat"))
	save(p, true, true)
	assert.Equal(t, []string{"b.dat", "x.dat"}, savedRecords(t, p))
	assert.Empty(t, p.droppedRecords, "the state save took them")

	p.recordAccessTime("d/c.dat", time.Unix(1_600_000_000, 0), st)
	p.noteStored(storedJob(root, "b.dat", "d/c.dat"))
	save(p, true, true)
	assert.Equal(t, []string{"x.dat"}, savedRecords(t, p), "a later save drops the files it stores")
	assert.Empty(t, p.accessRecords)

	p.noteStored(storedJob(root, "x.dat"))
	save(p, true, false) // may land late: none goes from then on
	assert.Equal(t, []string{"x.dat"}, savedRecords(t, p))
}

// TestSaveLocalState_TakesTheDroppedRecordsOfAStateWithNoTierSettings pins
// #1955 review round 2, L1. A state with no tier settings, one saved before
// #1011 and resumed with --auto-tier, records no access times. Only the merge
// that a state with tier settings makes took the dropped records, so for such
// a state they grew for the whole run. Every state save takes them now.
func TestSaveLocalState_TakesTheDroppedRecordsOfAStateWithNoTierSettings(t *testing.T) {
	root := filepath.Join(t.TempDir(), "src")
	p := recordingPipeline(t, root)
	p.uploadState.(*resume.UploadState).Settings.Tier = nil
	p.noteStored(storedJob(root, "a.dat", "b.dat"))
	save(p, true, true)
	require.ElementsMatch(t, []string{"a.dat", "b.dat"}, p.droppedRecords)
	require.NoError(t, p.saveLocalState())
	assert.Empty(t, p.droppedRecords)
	st, err := resume.LoadState(p.config.UploadID)
	require.NoError(t, err)
	require.NotNil(t, st.Settings)
	assert.Nil(t, st.Settings.Tier, "and the state records none")
}

// TestNoteStored_NotesNothingForARunThatRecordsNothing: a run that records no
// access times (no --auto-tier) notes no stored files, so nothing grows for
// it.
func TestNoteStored_NotesNothingForARunThatRecordsNothing(t *testing.T) {
	root := t.TempDir()
	p := &Pipeline{config: &PipelineConfig{UseRealS3: true, EnablePartialManifest: true},
		manifestBuilder: struct{}{}, multiPrefixUploader: &S3MultiPrefixUploaderStage{}, scanRoot: root}
	p.noteStored(storedJob(root, "a.dat"))
	assert.Empty(t, p.storedUnsaved)
	save(p, true, true)
	assert.Nil(t, p.accessRecords)
	assert.Empty(t, p.droppedRecords)
	assert.NotPanics(t, func() { p.noteStored(nil) })
}
