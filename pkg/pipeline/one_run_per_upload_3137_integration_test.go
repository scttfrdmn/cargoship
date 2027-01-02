//go:build integration

package pipeline

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/chunking"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// chunkPutFault refuses each chunk PUT after the first pass with 403
// AccessDenied, as a policy that denies the write would, so the run that
// sends them fails, and its failure cleanup runs (#3137). headFault, when
// set, refuses with 403 a HEAD of a key holding it once a chunk PUT was
// refused, as S3 answers a HEAD of a missing key to a role without
// s3:ListBucket.
type chunkPutFault struct {
	next      http.RoundTripper
	pass      int64
	headFault string
	puts      atomic.Int64
	refused   atomic.Int64
}

func (f *chunkPutFault) RoundTrip(r *http.Request) (*http.Response, error) {
	put := r.Method == http.MethodPut && strings.Contains(r.URL.Path, "/chunk-") && f.puts.Add(1) > f.pass
	head := f.headFault != "" && r.Method == http.MethodHead && strings.Contains(r.URL.Path, f.headFault) &&
		f.refused.Load() > 0
	if !put && !head {
		return f.next.RoundTrip(r)
	}
	if put {
		f.refused.Add(1)
	}
	if r.Body != nil {
		_, _ = io.Copy(io.Discard, r.Body)
		_ = r.Body.Close()
	}
	body := `<?xml version="1.0" encoding="UTF-8"?><Error><Code>AccessDenied</Code><Message>injected</Message></Error>`
	if head {
		body = ""
	}
	return &http.Response{
		StatusCode: http.StatusForbidden, Status: "403 Forbidden",
		Header: http.Header{"Content-Type": []string{"application/xml"}},
		Body:   io.NopCloser(strings.NewReader(body)), Request: r,
	}, nil
}

// oneRunFixture is an upload of a small chunked tree that the #3137 tests
// run twice at once.
type oneRunFixture struct {
	*modeFixture
	src, prefix, id string
	base            PipelineConfig
}

func newOneRunFixture(t *testing.T, name string) *oneRunFixture {
	t.Helper()
	f := &oneRunFixture{modeFixture: newModeFixture(t), src: t.TempDir()}
	writePrefixedFiles(t, f.src, "a", 200, 40<<10) // 8 MB: several chunks of 1 MiB
	f.prefix = fmt.Sprintf("one-run-%s-%d", name, time.Now().UnixNano())
	f.id = fmt.Sprintf("20261230-%016x", time.Now().UnixNano())
	t.Cleanup(func() { _ = resume.RemoveStateAsAsked(f.id, io.Discard) })
	f.base = PipelineConfig{
		ScannerWorkers: 1, ArchiverWorkers: 1, UploaderWorkers: 1,
		S3Bucket: f.bucket, S3Prefix: f.prefix, S3Region: f.region,
		UseRealS3: true, S3PartSize: 5 << 20, UploadID: f.id,
		EnableManifest: true, EnablePartialManifest: true,
		CleanupOnFailure:            true, // as `cargoship upload --resume` runs
		PartialManifestSaveInterval: time.Hour, LocalStateSaveInterval: time.Hour,
		SourcePath: f.src, FileChecksums: true,
		ChunkingConfig: &chunking.ChunkingConfig{
			Workers: 1, AvailableMemory: 1 << 30,
			TargetChunkSize: 1 << 20, MinChunkSize: 512 << 10, MaxChunkSize: 1 << 20,
		},
		EnableMultiPrefix: true, ShardCount: 2, WorkersPerPrefix: 1,
	}
	RequireChunkedUpload(&f.base)
	return f
}

// interrupted leaves the upload as a run stopped after its first chunk
// leaves it: that chunk stored, the partial manifest that records it, and
// the local resume state.
func (f *oneRunFixture) interrupted(t *testing.T) {
	t.Helper()
	hold := &holdAfterFirstMatch{next: http.DefaultTransport, marker: "/chunk-"}
	first := f.base
	first.S3Client = f.client(hold)
	p, err := NewPipeline(&first)
	require.NoError(t, err)
	interruptAfterFirstRecorded(t, p, hold, f.src) // so the interrupt's partial manifest records the chunk
	partial, err := manifest.DownloadPartialManifestFromS3(f.ctx, f.plain, f.bucket, f.prefix, f.id)
	require.NoError(t, err, "the stopped run must have saved its partial manifest")
	require.NotEmpty(t, partial.Chunks, "the stopped run must have recorded a chunk")
}

// resumed is a resume of the upload as `upload --resume` builds it, whose
// requests go through rt.
func (f *oneRunFixture) resumed(t *testing.T, rt http.RoundTripper) *PipelineConfig {
	t.Helper()
	cfg := resumeConfig(t, f.base, f.id)
	cfg.S3Client = f.client(rt)
	return cfg
}

// missingChunks returns the chunks upload id's final manifest names that S3
// doesn't hold, and how many it names.
func (f *oneRunFixture) missingChunks(t *testing.T, id string) (missing []string, named int) {
	t.Helper()
	m, err := manifest.DownloadFromS3(f.ctx, f.plain, f.bucket, f.prefix, id)
	require.NoError(t, err, "upload %s's final manifest", id)
	for _, c := range m.Chunks {
		key := c.S3Key
		if !strings.HasPrefix(key, f.prefix+"/") {
			key = objectKeyFor(f.prefix, key)
		}
		_, err := f.plain.HeadObject(f.ctx, &s3.HeadObjectInput{Bucket: aws.String(f.bucket), Key: aws.String(key)})
		if err != nil {
			missing = append(missing, key)
		}
	}
	return missing, len(m.Chunks)
}

// onAnotherHost runs fn with a home directory of its own, so a pipeline made
// in it keeps its local state, and the lock on its upload's runs, where this
// test's other pipelines don't look: as a run on another host does. The
// lock is per machine (#3137); runs on two hosts are fenced in v0.59.0
// (#3112).
func onAnotherHost(t *testing.T, fn func()) {
	t.Helper()
	home, profile := os.Getenv("HOME"), os.Getenv("USERPROFILE")
	other := t.TempDir()
	t.Setenv("HOME", other)
	t.Setenv("USERPROFILE", other)
	defer func() {
		_ = os.Setenv("HOME", home)
		_ = os.Setenv("USERPROFILE", profile)
	}()
	fn()
}

// TestResume_ALosingRunsCleanupKeepsTheWinnersChunks pins #3137 (a): two
// resumes of one upload take the next chunk IDs from the same partial
// manifest, so they store at the same keys. The one that failed (R2) deleted,
// in its failure cleanup, each key it had sent that its own manifest doesn't
// record: the chunks of the manifest the other (R1) had published. Its
// cleanup looks for a final manifest of the upload first, and deletes
// nothing when one is stored. R1 runs as on another host, which the local
// lock doesn't exclude.
func TestResume_ALosingRunsCleanupKeepsTheWinnersChunks(t *testing.T) {
	f := newOneRunFixture(t, "a")
	f.interrupted(t)

	fault := &chunkPutFault{next: http.DefaultTransport}
	r2, err := NewPipeline(f.resumed(t, fault)) // made before R1 runs, as a second cron run is
	require.NoError(t, err)

	r1cfg := f.resumed(t, http.DefaultTransport) // from the state saved here
	onAnotherHost(t, func() {
		r1, err := NewPipeline(r1cfg)
		require.NoError(t, err)
		res, err := runClosed(f.ctx, r1, f.src)
		require.NoError(t, err)
		require.True(t, res.Success, "R1: %v", res.Errors)
	})

	res, _ := runClosed(f.ctx, r2, f.src)
	require.NotNil(t, res)
	require.False(t, res.Success, "R2's chunk PUTs are refused, so it fails")
	require.Positive(t, fault.refused.Load(), "R2 must have sent a chunk PUT")

	missing, named := f.missingChunks(t, f.id)
	assert.Empty(t, missing, "R1's published manifest names %d of %d chunk(s) R2's failure cleanup deleted",
		len(missing), named)
}

// TestResume_WithNoSavedProgressKeepsTheOriginalRunsChunks pins #3137 (b):
// a resume that found no saved progress in S3 runs as a fresh upload under
// the interrupted run's ID, which is exempt from the check that the ID is
// unused. The original run (O) may still be going, as it is before its first
// partial-manifest save, so the two store at the same keys, and the fresh
// run's failure cleanup (F) deleted every key it sent: chunks O's manifest
// names. The cleanup finds O's final manifest first now, and deletes
// nothing. O runs as on another host, past the lock.
func TestResume_WithNoSavedProgressKeepsTheOriginalRunsChunks(t *testing.T) {
	f := newOneRunFixture(t, "b")
	st := NewUploadState(&f.base) // O's state, saved before its first partial manifest
	require.NoError(t, resume.SaveState(st))

	fault := &chunkPutFault{next: http.DefaultTransport}
	fresh, err := NewPipeline(f.resumed(t, fault)) // made before O runs
	require.NoError(t, err)

	onAnotherHost(t, func() {
		cfg := f.base
		cfg.S3Client = f.plain
		o, err := NewPipeline(&cfg)
		require.NoError(t, err)
		res, err := runClosed(f.ctx, o, f.src)
		require.NoError(t, err)
		require.True(t, res.Success, "O: %v", res.Errors)
	})

	res, _ := runClosed(f.ctx, fresh, f.src)
	require.NotNil(t, res)
	require.False(t, res.Success, "F's chunk PUTs are refused, so it fails")
	require.Positive(t, fault.refused.Load(), "F must have sent a chunk PUT")

	missing, named := f.missingChunks(t, f.id)
	assert.Empty(t, missing, "O's published manifest names %d of %d chunk(s) F's failure cleanup deleted",
		len(missing), named)
}

// TestUpload_ASecondRunOfAnUploadOnThisMachineIsRefused pins #3137's local
// lock: nothing stopped a second run of an upload while one ran. A resume of
// it (here as a cron `upload --resume` would start one) is refused while a
// run of it under this state directory holds its lock, and the refusal names that run's
// process.
//
// #3155 review, round 3, item A: the lock was released as Run returned, so
// the deletes a command makes once the run returns, as a refused version's
// (refusedIncremental), ran without it, and a cron resume under this state directory
// could take it in between. It is held until Close now, which the command
// calls once its last cleanup or delete is done.
func TestUpload_ASecondRunOfAnUploadOnThisMachineIsRefused(t *testing.T) {
	f := newOneRunFixture(t, "lock")
	first := f.base
	first.S3Client = f.plain
	running, err := NewPipeline(&first)
	require.NoError(t, err)

	second := f.base
	second.S3Client = f.plain
	second.ResumeMode, second.ResumeUploadID = true, f.id
	_, err = NewPipeline(&second)
	require.Error(t, err, "a second run of upload %s under this state directory must be refused while one runs", f.id)
	assert.ErrorContains(t, err, fmt.Sprintf("pid %d", os.Getpid()), "the refusal names the process that holds the lock")
	assert.ErrorContains(t, err, f.id)

	res, err := running.Run(f.ctx, f.src)
	require.NoError(t, err)
	require.True(t, res.Success, "%v", res.Errors)

	again := f.base
	again.S3Client = f.plain
	again.ResumeMode, again.ResumeUploadID = true, f.id
	_, err = NewPipeline(&again)
	var locked *resume.UploadLockedError
	require.True(t, errors.As(err, &locked), "once Run returns, the lock is held until Close, for the deletes the "+
		"command makes then: a resume was let in: %v", err)

	require.NoError(t, running.Close())
	_, err = NewPipeline(&again)
	var done *CompletedUploadError
	assert.True(t, errors.As(err, &done), "once the pipeline is closed its lock is released, and a resume finds the "+
		"upload completed: %v", err)
}

// TestCleanup_DeletesNothingWhenTheFinalManifestCantBeChecked pins #3137's
// rule that a failure cleanup that can't tell whether a final manifest of
// the upload is stored deletes nothing: one another run of the upload wrote
// would name objects at this run's keys. The HEAD of it is refused here, as
// S3 refuses one of a missing key to a role without s3:ListBucket. The
// cleanup deleted the run's stored chunk.
func TestCleanup_DeletesNothingWhenTheFinalManifestCantBeChecked(t *testing.T) {
	f := newOneRunFixture(t, "head")
	fault := &chunkPutFault{next: http.DefaultTransport, pass: 1, headFault: "/uploads/" + f.id + "/manifest"}
	cfg := f.base
	cfg.S3Client = f.client(fault)
	p, err := NewPipeline(&cfg)
	require.NoError(t, err)
	res, _ := runClosed(f.ctx, p, f.src)
	require.NotNil(t, res)
	require.False(t, res.Success, "the run's later chunk PUTs are refused, so it fails")
	require.Positive(t, fault.refused.Load())

	var chunks []string
	for _, k := range f.keys(t, f.prefix) {
		if strings.Contains(k, "/chunk-") {
			chunks = append(chunks, k)
		}
	}
	assert.NotEmpty(t, chunks, "a cleanup that can't check for a final manifest must delete nothing: the run's "+
		"stored chunk was deleted")
	assert.False(t, res.Cleaned, "a cleanup that deleted nothing isn't one")
	assert.True(t, resume.StateExists(f.id), "and the local resume state is kept, for a resume to finish the upload")
	pm, err := manifest.DownloadPartialManifestFromS3(f.ctx, f.plain, f.bucket, f.prefix, f.id)
	require.NoError(t, err, "and the partial manifest, which a resume reads")
	assert.NotEmpty(t, pm.Chunks, "it records the chunk the run stored")
}

// headRefused answers a HEAD of a key holding match with 403, as S3 answers
// one of a missing key to a role without s3:ListBucket, and any HEAD to one
// without s3:GetObject.
type headRefused struct {
	next  http.RoundTripper
	match string
}

func (d headRefused) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Method != http.MethodHead || !strings.Contains(r.URL.Path, d.match) {
		return d.next.RoundTrip(r)
	}
	return &http.Response{
		StatusCode: http.StatusForbidden, Status: "403 Forbidden",
		Header: http.Header{}, Body: io.NopCloser(strings.NewReader("")), Request: r,
	}, nil
}

// cantTellCleanup runs the upload as a role without s3:ListBucket, whose
// HEAD of its final manifest S3 refuses, and whose later chunk PUTs are
// refused, so it fails and its cleanup can't tell whether a final manifest
// is stored (#3137). It returns what the cleanup says.
func (f *oneRunFixture) cantTellCleanup(t *testing.T) string {
	t.Helper()
	fault := &chunkPutFault{next: http.DefaultTransport, pass: 1, headFault: "/uploads/" + f.id + "/manifest"}
	cfg := f.base
	cfg.S3Client = f.client(fault)
	p, err := NewPipeline(&cfg)
	require.NoError(t, err)
	res, _ := runClosed(f.ctx, p, f.src)
	require.NotNil(t, res)
	require.False(t, res.Success, "the run's later chunk PUTs are refused, so it fails")
	for _, err := range res.Errors {
		if strings.Contains(err.Error(), "cleanup skipped") {
			return err.Error()
		}
	}
	t.Fatalf("the cleanup didn't say it was skipped: %v", res.Errors)
	return ""
}

// TestCleanup_ThatCantTellSaysHowAResumeCan pins #3155's review, finding 1:
// a cleanup that can't tell whether a final manifest is stored said that
// `cargoship resume <id>` continues the upload. The resume HEADs the same
// keys, and is refused on the same 403, as it must be: it can't tell either
// whether the upload completed. The cleanup names the cause now, and the
// way on: with s3:ListBucket granted, the resume it names completes the
// upload.
func TestCleanup_ThatCantTellSaysHowAResumeCan(t *testing.T) {
	f := newOneRunFixture(t, "advice")
	said := f.cantTellCleanup(t)
	assert.Contains(t, said, "s3:ListBucket", "the cleanup must name the permission the resume needs")
	assert.Contains(t, said, "`cargoship resume "+f.id+"`")

	denied := f.resumed(t, headRefused{next: http.DefaultTransport, match: "/uploads/" + f.id + "/manifest"})
	_, err := NewPipeline(denied)
	require.Error(t, err, "a resume that can't tell whether the upload completed must be refused, as the cleanup "+
		"says")
	assert.ErrorContains(t, err, "403")

	p, err := NewPipeline(f.resumed(t, http.DefaultTransport)) // s3:ListBucket granted: a missing key is a 404
	require.NoError(t, err, "the resume the cleanup names, with the permission it names granted")
	res, err := runClosed(f.ctx, p, f.src)
	require.NoError(t, err)
	require.True(t, res.Success, "%v", res.Errors)
	missing, named := f.missingChunks(t, f.id)
	assert.Positive(t, named)
	assert.Empty(t, missing)
}

// TestCleanup_ThatCantTellAdvisesNoDeleteThatIsRefused pins #3155's review,
// finding 2: a cleanup that can't tell whether a final manifest is stored
// said that `cargoship delete s3://.../uploads/<id>` removes the upload.
// That delete refuses an upload whose partial manifest was saved in the
// last five minutes, as the cleanup has just saved it (keepForResume), and
// it lists the upload, which a role without s3:ListBucket can't. It names
// no delete now.
func TestCleanup_ThatCantTellAdvisesNoDeleteThatIsRefused(t *testing.T) {
	f := newOneRunFixture(t, "nodelete")
	said := f.cantTellCleanup(t)
	assert.NotContains(t, said, "cargoship delete", "a delete copied from the advice as it is would be refused")
}

// TestCleanup_ThatCantTellNamesGetObjectToo pins #3155's review, round 2,
// finding 5: a HEAD S3 refuses with 403 is one of a missing key to a role
// without s3:ListBucket, or any to a role without s3:GetObject, or one a
// bucket policy denies it. The cleanup named s3:ListBucket alone, so a role
// that had it, and was denied s3:GetObject, as here, where S3 lists the
// upload but refuses the HEAD, was told to grant what it had, and its resume
// was refused again. It names both, and with s3:GetObject granted, the
// resume it names completes the upload.
func TestCleanup_ThatCantTellNamesGetObjectToo(t *testing.T) {
	f := newOneRunFixture(t, "getobject")
	said := f.cantTellCleanup(t)
	assert.Contains(t, said, "s3:GetObject", "the role has s3:ListBucket: naming it alone leaves the resume refused")
	assert.Contains(t, said, "`cargoship resume "+f.id+"`")

	// s3:ListBucket granted, s3:GetObject denied: as the advice said before.
	_, err := NewPipeline(f.resumed(t, headRefused{next: http.DefaultTransport, match: "/uploads/" + f.id + "/manifest"}))
	require.Error(t, err, "a resume with s3:ListBucket but without s3:GetObject is refused")

	p, err := NewPipeline(f.resumed(t, http.DefaultTransport)) // s3:GetObject granted
	require.NoError(t, err)
	res, err := runClosed(f.ctx, p, f.src)
	require.NoError(t, err)
	require.True(t, res.Success, "%v", res.Errors)
}

// TestCleanup_ThatCantTellNamesNoResumeWithNoStateDirectory pins #3155's
// review, round 2, finding 4: with no local resume state to resume from, a
// cleanup that couldn't tell named the `cargoship resume` that continues
// the upload, which has no state to resume. It says what is left in S3,
// that the state directory must be fixed first, and the delete's dry run,
// which tells whether another run completed the upload. Round 8: a run that
// can't take its lock is refused before it stores anything, so the state
// directory breaks here once the run holds the lock, as one a run under
// sudo takes from this user would, and the run's state can't be saved.
func TestCleanup_ThatCantTellNamesNoResumeWithNoStateDirectory(t *testing.T) {
	f := newOneRunFixture(t, "nostate")
	fault := &chunkPutFault{next: http.DefaultTransport, pass: 1, headFault: "/uploads/" + f.id + "/manifest"}
	cfg := f.base
	cfg.S3Client = f.client(fault)
	p, err := NewPipeline(&cfg)
	require.NoError(t, err)
	dir, err := resume.GetStateDir()
	require.NoError(t, err)
	aside := dir + ".aside-3155"
	require.NoError(t, os.Rename(dir, aside), "the run holds its lock file open, wherever it is")
	require.NoError(t, os.WriteFile(dir, []byte("cargoship-test 3155: not a directory\n"), 0o600))
	t.Cleanup(func() { _ = os.Remove(dir); _ = os.Rename(aside, dir) })
	res, _ := runClosed(f.ctx, p, f.src)
	require.NotNil(t, res)
	var said string
	for _, err := range res.Errors {
		if strings.Contains(err.Error(), "cleanup skipped") {
			said = err.Error()
		}
	}
	require.NotEmpty(t, said, "the cleanup didn't say it was skipped: %v", res.Errors)
	assert.NotContains(t, said, "cargoship resume", "no resume on this machine can continue the upload")
	assert.Contains(t, said, "s3://"+f.bucket+"/"+f.prefix+"/uploads/"+f.id, "it says where what is left is")
	assert.Contains(t, said, "local resume state directory")
	assert.Contains(t, said, "cargoship delete s3://"+f.bucket+"/"+f.prefix+"/uploads/"+f.id+" --dry-run")
}
