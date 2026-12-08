//go:build integration

package cmd

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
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
// exit 1. Nothing is stored either way.
func TestResume_AModelessStateWithChunkFlags(t *testing.T) {
	e := newUploadEmulator(t)
	src := smallTree(t) // automatic mode would go direct
	data, err := os.ReadFile(filepath.Join(src, "a.txt"))
	require.NoError(t, err)
	for i, rc := range modelessResumes {
		for j, tc := range []struct {
			name   string
			denied bool
			exit   int
			want   string
		}{
			{"listed direct", false, ExitUsage, " stores each file as its own object, in no chunk, and "},
			{"the listing denied", true, 1, "resume refused: nothing here records how upload "},
		} {
			t.Run(rc.name+", "+tc.name, func(t *testing.T) {
				prefix := "resume-modeless-2022-" + string(rune('a'+2*i+j))
				id := "20261208-modeless2022" + string(rune('a'+2*i+j))
				e.saveInterruptedState(t, src, prefix, id, "") // as v0.46.0 and earlier saved it
				e.storeUnder(t, prefix, id, "files/a.txt", data)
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
