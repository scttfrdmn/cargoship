//go:build integration

package cmd

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// modelessResume is a resume, with a chunk flag, of upload id of src under
// prefix, by one of the commands that resume an upload by its local state.
type modelessResume struct {
	name, flag string
	run        func(t *testing.T, e *uploadEmulator, src, prefix, id string) (string, error)
}

// modelessResumes are `create upload --resume --shards 4` and `upload
// --resume --shard-count 4`, each returning everything it printed.
var modelessResumes = []modelessResume{
	{"create upload --resume", "--shards", func(t *testing.T, e *uploadEmulator, src, prefix, id string) (string, error) {
		return e.createUploadLoud(t, src, "--prefix", prefix, "--resume", "--upload-id", id, "--shards", "4")
	}},
	{"upload --resume", "--shard-count", func(t *testing.T, e *uploadEmulator, src, prefix, _ string) (string, error) {
		var out string
		var err error
		stdout := captureStdout(t, func() { out, err = e.uploadLoud(t, src, prefix, "--resume", "--shard-count", "4") })
		return out + stdout, err
	}},
}

// storeUnder stores body at name under upload id at prefix, as the run that
// was interrupted stored it.
func (e *uploadEmulator) storeUnder(t *testing.T, prefix, id, name string, body []byte) {
	t.Helper()
	_, err := e.s3.PutObject(context.Background(), &s3.PutObjectInput{Bucket: aws.String(e.bucket),
		Key: aws.String(manifest.UploadKey(prefix, id, name)), Body: strings.NewReader(string(body))})
	require.NoError(t, err)
}

// storeDirectPartial stores the partial manifest of direct upload id of src
// under prefix that records name, a file of src, stored at its object under
// files/, as a direct run saves it once that file is stored.
func (e *uploadEmulator) storeDirectPartial(t *testing.T, src, prefix, id, name string) {
	t.Helper()
	path := filepath.Join(src, name)
	info, err := os.Stat(path)
	require.NoError(t, err)
	b, err := manifest.NewBuilder(id, src, e.bucket, manifest.NormalizePrefix(prefix), testRegion)
	require.NoError(t, err)
	b.AddFile(manifest.FileEntry{Path: path, Size: info.Size(), ModTime: info.ModTime()})
	b.RecordDirect(path, manifest.DirectFileRecord{S3Key: manifest.UploadKey(prefix, id, "files/"+name),
		Size: info.Size(), ModTime: info.ModTime(), Mode: 0o600, ETag: "e"})
	data, err := b.Build().ToJSONCompressed()
	require.NoError(t, err)
	e.storeUnder(t, prefix, id, manifest.PartialManifestFileNameGZ, data)
}

// TestResume_AModelessStateWithChunkFlags pins #2022. A local resume state
// saved by v0.46.0 or earlier records no transfer mode, and a run
// interrupted before its first partial-manifest save leaves nothing else
// that does. Only the objects it stored show how the upload stores its
// files. With a chunk flag, `create upload --resume` neither listed them nor
// refused, since its listing was only for an upload with no local state, and
// `upload --resume` skipped #1461's refusal, since the state gave no mode:
//   - listed direct, each said it packed every file into chunks, and the
//     pipeline, finding the object, resumed direct, so the flag was ignored;
//   - with the listing denied, each resumed into chunks, and the direct
//     object the interrupted run stored was left, named by no manifest, and
//     billed.
//
// They list the objects now, as with no local state (#1856): a direct
// upload refuses the flags, exit 2, and a listing that fails refuses them,
// exit 1. Nothing is stored either way. #2091 review M1: a partial manifest
// that records the file stored says the upload is direct, so the flags are
// refused, exit 2, with no listing to fail; upload listed, and exited 1.
func TestResume_AModelessStateWithChunkFlags(t *testing.T) {
	e := newUploadEmulator(t)
	src := smallTree(t) // automatic mode would go direct
	data, err := os.ReadFile(filepath.Join(src, "a.txt"))
	require.NoError(t, err)
	for i, rc := range modelessResumes {
		for j, tc := range []struct {
			name            string
			partial, denied bool
			exit            int
			want            string
		}{
			{"listed direct", false, false, ExitUsage, " stores each file as its own object, in no chunk, and "},
			{"the listing denied", false, true, 1, "resume refused: nothing here records how upload "},
			{"a partial manifest records it, the listing denied", true, true, ExitUsage,
				" stores each file as its own object, in no chunk, and "},
		} {
			t.Run(rc.name+", "+tc.name, func(t *testing.T) {
				prefix := "resume-modeless-2022-" + string(rune('a'+3*i+j))
				id := "20261208-modeless2022" + string(rune('a'+3*i+j))
				e.saveInterruptedState(t, src, prefix, id, "") // as v0.46.0 and earlier saved it
				e.storeUnder(t, prefix, id, "files/a.txt", data)
				if tc.partial {
					e.storeDirectPartial(t, src, prefix, id, "a.txt")
				}
				before := e.keys(t, prefix)
				if tc.denied {
					failModeListings(t, prefix, id, -1, http.StatusForbidden, "AccessDenied")
				}

				out, err := rc.run(t, e, src, prefix, id)
				require.Error(t, err, out)
				assert.Equal(t, tc.exit, ExitCode(err), "%v", err)
				assert.ErrorContains(t, err, tc.want)
				assert.ErrorContains(t, err, rc.flag, "names the flag")
				assert.NotContains(t, out, chunkFlagNotice, "a refused resume says nothing of packing into chunks")
				assert.ElementsMatch(t, before, e.keys(t, prefix), "nothing is uploaded or deleted")
			})
		}
	}
}

// TestResume_AModelessStateTakesChunkFlagsWhereTheyApply is #2022's
// control: a mode-less state's upload whose objects are chunks, or that
// stored none, takes the flags and resumes into chunks, listed once for its
// mode, which the pipeline keeps.
func TestResume_AModelessStateTakesChunkFlagsWhereTheyApply(t *testing.T) {
	e := newUploadEmulator(t)
	src := smallTree(t) // automatic mode would go direct
	for i, rc := range modelessResumes {
		for j, stored := range []string{"shard-0/chunk-0.tar", ""} {
			t.Run(rc.name+", stored "+stored, func(t *testing.T) {
				prefix := "resume-modeless-ok-2022-" + string(rune('a'+2*i+j))
				id := "20261208-modelessok2022" + string(rune('a'+2*i+j))
				e.saveInterruptedState(t, src, prefix, id, "")
				if stored != "" {
					e.storeUnder(t, prefix, id, stored, []byte("cargoship-test 2022 chunk"))
				}
				listed := failModeListings(t, prefix, id, 0, 0, "") // counts them

				out, err := rc.run(t, e, src, prefix, id)
				require.NoError(t, err, out)
				assert.Contains(t, out, rc.flag+" shapes "+chunkFlagNotice)
				ms := e.manifestsUnder(t, prefix)
				require.Len(t, ms, 1)
				assert.Positive(t, ms[0].TotalChunks, "the upload is in chunks")
				assert.Equal(t, int64(1), listed.Load(), "the upload's objects are listed once for its mode")
			})
		}
	}
}

// TestUploadResume_AModelessStateWhosePartialRecordsChunks pins #2091
// review M1. A chunked upload interrupted once its first chunk was stored
// has a partial manifest that records the chunk, beside a local state that
// records no mode, as v0.46.0 saved it. `upload --resume --shard-count 2`
// listed the upload's objects whenever the state recorded no mode, so with
// the listing denied it exited 1, saying nothing recorded how the upload
// stores its files, where v0.51.1 completed it in chunks. The partial
// manifest is asked first now, as create upload asks it, and the resume
// completes, listing nothing to judge the flag.
func TestUploadResume_AModelessStateWhosePartialRecordsChunks(t *testing.T) {
	e := newUploadEmulator(t)
	src := interruptedSource(t)
	prefix := fmt.Sprintf("resume-modeless-chunked-2022-%d", time.Now().UnixNano())
	id := fmt.Sprintf("20261208-%016x", time.Now().UnixNano())
	e.interruptedUploadWith(t, src, prefix, id, func(*pipeline.PipelineConfig) {})
	st, err := resume.LoadState(id)
	require.NoError(t, err)
	require.Equal(t, resume.TransferModeChunked, st.Settings.TransferMode)
	st.Settings.TransferMode = "" // as v0.46.0 and earlier saved it
	require.NoError(t, resume.SaveState(st))
	pm, err := manifest.DownloadPartialManifestFromS3(context.Background(), e.s3, e.bucket, prefix, id)
	require.NoError(t, err)
	require.NotEmpty(t, pm.Chunks, "the partial manifest records the stored chunk")
	listed := failModeListings(t, prefix, id, -1, http.StatusForbidden, "AccessDenied")

	out, err := e.upload(t, src, prefix, "--resume", "--shard-count", "2")
	require.NoError(t, err, out)
	assert.Zero(t, listed.Load(), "the partial manifest says how it stores its files; nothing lists them")
	ms := e.manifestsUnder(t, prefix)
	require.Len(t, ms, 1)
	assert.Equal(t, id, ms[0].UploadID)
	assert.Positive(t, ms[0].TotalChunks, "the upload is in chunks")
	assert.Len(t, ms[0].Files, interruptedFiles, "and complete")
}

// TestModelessResumeMode_AnsweredYes pins #2091 review nit 1: after a "yes"
// at upload's prompt, a refusal of the chunk flags says that answering no
// starts a new upload, as settleResume's refusals do. With --resume there is
// no prompt, and it doesn't say it.
func TestModelessResumeMode_AnsweredYes(t *testing.T) {
	const suffix = "Answering no to the prompt starts a new upload instead"
	e := newUploadEmulator(t)
	src := smallTree(t)
	const prefix, id = "resume-modeless-answered-2022", "20261208-modelessanswered2022"
	e.storeDirectPartial(t, src, prefix, id, "a.txt")
	for _, answered := range []bool{true, false} {
		_, listed, err := modelessResumeMode(context.Background(), e.s3, e.bucket, prefix, id, []string{"--shard-count"},
			resumeAsked{}.restart(), answered)
		require.Error(t, err)
		assert.False(t, listed)
		assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
		assert.ErrorContains(t, err, " stores each file as its own object, in no chunk, and --shard-count shapes chunks")
		assert.ErrorContains(t, err, "or use --force-restart to start a new upload")
		if answered {
			assert.ErrorContains(t, err, suffix, "after a yes at the prompt")
		} else {
			assert.NotContains(t, err.Error(), suffix, "with --resume, nothing was asked")
		}
	}
}
