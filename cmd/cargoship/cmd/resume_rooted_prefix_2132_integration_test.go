//go:build integration

package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/floor"
	"github.com/scttfrdmn/cargoship/internal/shellarg"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// stateV0431 is a local resume state as v0.43.1 saved it
// (v0.43.1:pkg/resume/types.go, UploadState): it records no settings, and
// its prefix is the destination's as typed, past the bucket's slash, with a
// trailing slash trimmed (v0.43.1:cmd/cargoship/cmd/upload.go,
// parseS3Destination), so `s3://b//x` is "/x" and `s3://b/x///` is "x//".
type stateV0431 struct {
	UploadID        string            `json:"upload_id"`
	StartTime       time.Time         `json:"start_time"`
	LastSave        time.Time         `json:"last_save_time"`
	SourceDir       string            `json:"source_dir"`
	Bucket          string            `json:"bucket"`
	Prefix          string            `json:"prefix"`
	Region          string            `json:"region,omitempty"`
	StorageClass    string            `json:"storage_class,omitempty"`
	KMSKeyID        string            `json:"kms_key_id,omitempty"`
	EncryptManifest bool              `json:"encrypt_manifest"`
	ChunkSizeMB     int               `json:"chunk_size_mb,omitempty"`
	ShardCount      int               `json:"shard_count,omitempty"`
	TotalFiles      int64             `json:"total_files"`
	TotalBytes      int64             `json:"total_bytes"`
	CompletedFiles  int64             `json:"completed_files"`
	CompletedBytes  int64             `json:"completed_bytes"`
	Shards          []shardStateV0431 `json:"shards,omitempty"`
	FileHashes      map[string]string `json:"file_hashes,omitempty"`
	// Floor is the format floor (#3166), and Settings the settings every
	// state records (#3170), which v0.43.1 never wrote: stoppedV0431 sets
	// them, so what is refused is the prefix.
	Floor    string         `json:"format_floor,omitempty"`
	Settings *settingsV0431 `json:"settings,omitempty"`
}

// settingsV0431 is what every state's settings record (#3170 review,
// finding 1: each key whose field has no omitempty), for stoppedV0431.
type settingsV0431 struct {
	FileChecksums bool  `json:"file_checksums"`
	FrameSize     int64 `json:"frame_size"`
}

// shardStateV0431 is v0.43.1's ShardState.
type shardStateV0431 struct {
	ShardID         int   `json:"shard_id"`
	CompletedFiles  int64 `json:"completed_files"`
	CompletedBytes  int64 `json:"completed_bytes"`
	CompletedChunks int   `json:"completed_chunks,omitempty"`
}

// saveStateV0431 saves st where v0.43.1 saved it, as it saved it: indented
// JSON, mode 0644, at ~/.cargoship/state/<id>.json (v0.43.1:pkg/resume/state.go,
// SaveState). It returns the file's path.
func saveStateV0431(t *testing.T, st stateV0431) string {
	t.Helper()
	dir, err := resume.GetStateDir()
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(dir, 0o755))
	data, err := json.MarshalIndent(st, "", "  ")
	require.NoError(t, err)
	path := filepath.Join(dir, st.UploadID+resume.StateFileExtension)
	require.NoError(t, os.WriteFile(path, data, 0o644))
	t.Cleanup(func() { _ = resume.RemoveStateAsAsked(st.UploadID) })
	return path
}

// stoppedV0431 saves the state v0.43.1 left of upload id of src, stopped
// after its first chunk under prefix, as typed, with the format floor
// (#3166) and the settings (#3170) added, so the prefix is what a resume of
// it is refused for, and returns the state file's path. v0.43.1's own,
// which carries no floor, is refused by the floor first (stateV0431Of).
func (e *uploadEmulator) stoppedV0431(t *testing.T, src, prefix, id string) string {
	t.Helper()
	st := e.stateV0431Of(src, prefix, id)
	st.Floor, st.Settings = floor.Mark, &settingsV0431{FileChecksums: true}
	return saveStateV0431(t, st)
}

// stateV0431Of is the state v0.43.1 left of upload id of src, stopped after
// its first chunk under prefix, as typed, as that release saved it.
func (e *uploadEmulator) stateV0431Of(src, prefix, id string) stateV0431 {
	started := time.Now().Add(-time.Hour)
	return stateV0431{
		UploadID: id, StartTime: started, LastSave: started.Add(time.Minute),
		SourceDir: src, Bucket: e.bucket, Prefix: prefix, Region: testRegion, StorageClass: "STANDARD",
		ShardCount: 2, TotalFiles: interruptedFiles, TotalBytes: interruptedFiles * 4 << 10,
		CompletedFiles: 400, CompletedBytes: 400 * 4 << 10,
		Shards: []shardStateV0431{{ShardID: 0, CompletedFiles: 400, CompletedBytes: 400 * 4 << 10, CompletedChunks: 1},
			{ShardID: 1}},
	}
}

// stoppedV044 leaves upload id of src as v0.44.0 and v0.44.1 left one that
// `create upload --prefix /x` started and that stopped after its first chunk
// (#2132 review, B2), and returns its state file's path. Those releases
// passed --prefix as typed (#1151 normalized it in v0.45.0), so the state
// records "/x", the chunks are under /x/uploads/<id>/ (objectKeyFor), and the
// partial manifest, which records "/x" too, is under the normalized
// x/uploads/<id>/ (#1012). This build's pipeline, given that prefix, stores
// the upload the same way.
func (e *uploadEmulator) stoppedV044(t *testing.T, src, id string) string {
	t.Helper()
	e.interruptedUploadWith(t, src, "/x", id, func(*pipeline.PipelineConfig) {})
	m, err := manifest.DownloadPartialManifestFromS3(context.Background(), e.s3, e.bucket, "x", id)
	require.NoError(t, err, "the partial manifest is under x/uploads/%s/", id)
	require.Equal(t, "/x", m.Prefix, "it records the prefix as typed")
	require.NotEmpty(t, m.Chunks, "it records the chunk the run stored")
	require.NotEmpty(t, e.keys(t, "/x"), "the chunks are under /x/uploads/%s/", id)
	st, err := resume.LoadState(id)
	require.NoError(t, err)
	require.Equal(t, "/x", st.Prefix)
	dir, err := resume.GetStateDir()
	require.NoError(t, err)
	return filepath.Join(dir, id+resume.StateFileExtension)
}

// bucketObjects returns the ETag of every object in the emulator's bucket,
// by key.
func (e *uploadEmulator) bucketObjects(t *testing.T) map[string]string {
	t.Helper()
	objects := map[string]string{}
	p := s3.NewListObjectsV2Paginator(e.s3, &s3.ListObjectsV2Input{Bucket: aws.String(e.bucket)})
	for p.HasMorePages() {
		page, err := p.NextPage(context.Background())
		require.NoError(t, err)
		for _, o := range page.Contents {
			objects[aws.ToString(o.Key)] = aws.ToString(o.ETag)
		}
	}
	return objects
}

// strayRefusal is what a test of a refused resume of an upload saved with a
// stray prefix checks.
type strayRefusal struct {
	id, prefix, src string
	before          map[string]string // the bucket's objects before the resume
	state, saved    string            // the local state file and its content; "" when there is none
}

// assertRefused checks that err refuses the resume r describes, before any
// write: it names the prefix, each place the stopped run's objects can be,
// and the ways on, and the bucket and the local state are as they were.
func (r strayRefusal) assertRefused(t *testing.T, e *uploadEmulator, out string, err error) {
	t.Helper()
	if err == nil {
		t.Logf("the resume stored or replaced %d object(s)", len(diffObjects(r.before, e.bucketObjects(t))))
	}
	require.Error(t, err, "a resume of upload %s, saved with the prefix %q:\n%s", r.id, r.prefix, out)
	t.Log(err)
	assert.Equal(t, ExitError, ExitCode(err))
	root := r.prefix + "/uploads/" + r.id + "/"
	// #2132 review round 2, M1: releases before v0.52.0 path.Join-ed a direct
	// file's key, which collapses "//".
	direct := path.Join(r.prefix, "uploads", r.id) + "/"
	dest := "s3://" + e.bucket
	if p := manifest.NormalizePrefix(r.prefix); p != "" {
		dest += "/" + p
	}
	assert.ErrorContains(t, err, "refusing to resume upload "+r.id+": ")
	assert.ErrorContains(t, err, fmt.Sprintf("records the prefix %q", r.prefix))
	assert.ErrorContains(t, err, "The stopped run's objects are in bucket "+e.bucket+", under the key prefix "+root)
	if direct != root {
		assert.ErrorContains(t, err, "or, for a direct upload, under "+direct+",")
	} else {
		assert.NotContains(t, err.Error(), "for a direct upload")
	}
	assert.ErrorContains(t, err, "its partial manifest is at "+manifest.UploadKey(r.prefix, r.id, manifest.PartialManifestFileNameGZ)+
		", or "+manifest.UploadKey(r.prefix, r.id, manifest.PartialEncryptedManifestFileNameGZ)+" with --encrypt-manifest")
	if manifest.IsRootedPrefix(r.prefix) {
		// The #2139 review's Q3: the readers find a "/x" upload's objects
		// under /x/uploads/<id>/ since #2139; the listers don't. #2553
		// review, N4: delete deletes one with its manifest (#2141).
		assert.ErrorContains(t, err, "The readers find what such a release stored under "+root+", and `cargoship "+
			"delete` deletes an upload stored there with its manifest, but refuses one with no manifest whose "+
			"objects are there")
		assert.ErrorContains(t, err, "apart from the objects the stopped run stored under "+root+", so the upload "+
			"would be held rooted (#2141)")
		assert.NotContains(t, err.Error(), "no reader looks")
	} else {
		assert.ErrorContains(t, err, "so a chunked upload couldn't be restored")
	}
	assert.ErrorContains(t, err, "Nothing was written")
	assert.ErrorContains(t, err, fmt.Sprintf("`cargoship upload %s %s`", shellarg.Quote(r.src), shellarg.Quote(dest)))
	assert.ErrorContains(t, err, "`cargoship resume clean "+r.id+"`")
	assert.ErrorContains(t, err, "https://cargoship.app/guides/resuming#removing-what-a-stopped-run-stored-under-a-stray-prefix")
	assert.NotContains(t, err.Error(), "aws s3 rm", "the guide gives the commands")
	assert.NotContains(t, out, "Resuming upload")
	assert.NotContains(t, out, "resumed and completed")
	assert.Empty(t, diffObjects(r.before, e.bucketObjects(t)), "nothing is stored, and nothing replaced")
	if r.state != "" {
		now, err := os.ReadFile(r.state)
		require.NoError(t, err)
		assert.Equal(t, r.saved, string(now), "the state isn't saved again")
	}
}

// assertFloorRefused checks that err refuses the resume r describes for the
// format floor (#3166), exit 1, before any write: the state was saved by a
// release before v0.58.0, so its prefix isn't looked at, and the bucket and
// the local state are as they were.
func (r strayRefusal) assertFloorRefused(t *testing.T, e *uploadEmulator, out string, err error) {
	t.Helper()
	require.Error(t, err, "a resume of upload %s, saved with no format floor:\n%s", r.id, out)
	assert.Equal(t, ExitError, ExitCode(err))
	assert.ErrorContains(t, err, "the resume state of upload "+r.id+": "+floor.Message)
	assert.NotContains(t, err.Error(), "records the prefix")
	assert.Empty(t, diffObjects(r.before, e.bucketObjects(t)), "nothing is stored, and nothing replaced")
	now, rerr := os.ReadFile(r.state)
	require.NoError(t, rerr)
	assert.Equal(t, r.saved, string(now), "the state is left as it was")
}

// diffObjects returns the keys stored, replaced or removed from before to now.
func diffObjects(before, now map[string]string) []string {
	var keys []string
	for k, etag := range now {
		if before[k] != etag {
			keys = append(keys, k)
		}
	}
	for k := range before {
		if _, ok := now[k]; !ok {
			keys = append(keys, k)
		}
	}
	return keys
}

// readState returns the content of the state file at path.
func readState(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	return string(data)
}

// TestResume_AStateAStrayPrefixRecordsIsRefused pins #2132 (a) and its
// review's B1 and M1. The pipeline keys an upload's objects with the prefix
// as given (objectKeyFor), and its manifest with the normalized one, and the
// readers look only under <p>/uploads/ and <p>//uploads/. A state whose
// prefix starts with "/" or ends in "//" keys them elsewhere:
//
//   - A release before v0.44.0 (#1012) kept the slash after the bucket in
//     `s3://b//x`, so a state saved there records "/x", and trimmed only one
//     slash from the end of `s3://b/x///`, which is "x//".
//   - v0.44.0 and v0.44.1's `create upload` saved --prefix as typed, so
//     --prefix /x left a state of "/x", its chunks under /x/uploads/<id>/
//     and its partial manifest under x/uploads/<id>/.
//
// `cargoship resume <id>` of any of them stored the upload's manifest under
// the normalized prefix and its chunks where no reader looks, and reported it
// complete, though `restore` couldn't read it back. It is refused, exit 1,
// before any write, naming the upload, where its objects are, and how to
// start it again and remove them.
//
// The #2132 review's second round (M1): those releases keyed a direct
// upload's files with path.Join, which collapses "//", so under x// a direct
// run's files are under x/uploads/<id>/, not the chunks' x///uploads/<id>/.
// The refusal named only the chunks' root, where nothing is, and gave
// commands that didn't reach the files.
//
// Since the format floor (#3166) a state those releases saved is refused
// for that first: the cases carry the floor, so the prefix is what is
// refused, and one, as v0.43.1 saved it, shows the floor's refusal.
func TestResume_AStateAStrayPrefixRecordsIsRefused(t *testing.T) {
	for _, tc := range []struct {
		name, prefix string
		v044         bool   // stopped by v0.44.x's create upload, not v0.43.1's upload
		file         string // the key of the file a direct run stored, under its path.Join root; "" for a chunked run
		floorless    bool   // the state as v0.43.1 saved it, with no format floor (#3166)
	}{
		{name: "/x, from s3://b//x", prefix: "/x"},
		{name: "/, from s3://b/// or --prefix /", prefix: "/"},
		{name: "x//, from s3://b/x///", prefix: "x//"},
		{name: "x/y//, from s3://b/x/y///", prefix: "x/y//"},
		{name: "/x, from v0.44.x's create upload --prefix /x", prefix: "/x", v044: true},
		{name: "x//, a direct upload", prefix: "x//", file: "x/uploads/%s/a.txt"},
		{name: "/x, as v0.43.1 saved it, with no format floor", prefix: "/x", floorless: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUploadEmulator(t)
			src, err := filepath.Abs(interruptedSource(t))
			require.NoError(t, err)
			id := fmt.Sprintf("20261209-%016x", time.Now().UnixNano())
			var state string
			switch {
			case tc.v044:
				state = e.stoppedV044(t, src, id)
			case tc.floorless:
				state = saveStateV0431(t, e.stateV0431Of(src, tc.prefix, id))
			default:
				state = e.stoppedV0431(t, src, tc.prefix, id)
			}
			if tc.file != "" {
				key := fmt.Sprintf(tc.file, id)
				_, err := e.s3.PutObject(context.Background(), &s3.PutObjectInput{Bucket: aws.String(e.bucket),
					Key: aws.String(key), Body: strings.NewReader("cargoship-test 2132 direct\n")})
				require.NoError(t, err)
				require.True(t, strings.HasPrefix(key, path.Join(tc.prefix, "uploads", id)+"/"),
					"the file is where a direct run before v0.52.0 stored it")
			}
			r := strayRefusal{id: id, prefix: tc.prefix, src: src, before: e.bucketObjects(t), state: state, saved: readState(t, state)}

			out, err := runResumeCmd(t, id)
			if tc.floorless {
				r.assertFloorRefused(t, e, out, err)
				return
			}
			r.assertRefused(t, e, out, err)
		})
	}
}
