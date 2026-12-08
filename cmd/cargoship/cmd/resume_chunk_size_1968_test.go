package cmd

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestResumeChunkSize pins #1968's rule for the chunk size a resume packs
// the files it hasn't stored into: the fixed one the upload was started with,
// which its state records, or adaptive sizes when it recorded none. A
// --chunk-size-mb that names another exits 2. A state saved before v0.51.0
// records create upload's --chunk-size-mb, 200 by default, which nothing
// applied, so that upload was adaptive. A state that isn't the upload's local
// one records no size, so the flag's is taken.
func TestResumeChunkSize(t *testing.T) {
	const restart = "or run it without --resume to start a new upload"
	fixed := &resume.UploadState{UploadID: "u", ChunkSizeMB: 64, ChunkSizeFixed: true}
	adaptive := &resume.UploadState{UploadID: "u"}
	old := &resume.UploadState{UploadID: "u", ChunkSizeMB: 200} // saved before v0.51.0 (#1492)
	for _, tc := range []struct {
		name     string
		state    *resume.UploadState
		flag     int
		flagSet  bool
		recorded bool
		want     int
		refused  string
	}{
		{"a fixed size", fixed, 0, false, true, 64, ""},
		{"a fixed size, with its own --chunk-size-mb", fixed, 64, true, true, 64, ""},
		{"a fixed size, with another --chunk-size-mb", fixed, 5, true, true, 0,
			"upload u was started with --chunk-size-mb 64, and --chunk-size-mb is 5; resume it without --chunk-size-mb, " +
				"or with --chunk-size-mb 64, " + restart},
		{"a fixed size, with --chunk-size-mb 0", fixed, 0, true, true, 0,
			"upload u was started with --chunk-size-mb 64, and --chunk-size-mb is 0"},
		{"adaptive sizes", adaptive, 0, false, true, 0, ""},
		{"adaptive sizes, with --chunk-size-mb 0", adaptive, 0, true, true, 0, ""},
		{"adaptive sizes, with a --chunk-size-mb", adaptive, 5, true, true, 0,
			"upload u was started with adaptive chunk sizes, and --chunk-size-mb is 5; resume it without --chunk-size-mb, " +
				restart},
		{"a state saved before v0.51.0", old, 0, false, true, 0, ""},
		// #1975 review (N3): which it says, since that size was passed.
		{"a state saved before v0.51.0, with its recorded size", old, 200, true, true, 0,
			"upload u was started with adaptive chunk sizes (before v0.51.0, --chunk-size-mb wasn't applied), and " +
				"--chunk-size-mb is 200; resume it without --chunk-size-mb, " + restart},
		{"no local state", fixed, 5, true, false, 5, ""},
		{"no state", nil, 5, true, true, 5, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := resumeChunkSize(tc.state, tc.flag, tc.flagSet, tc.recorded, restart)
			if tc.refused != "" {
				require.Error(t, err)
				assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
				assert.ErrorContains(t, err, tc.refused)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

// TestKeptOnResume_KeepsTheChunkSize pins #1968 in keptOnResume, which both
// `upload --resume` and `create upload --resume` settle a resume with:
// the state's fixed size is kept, create upload's --chunk-size-mb that names
// another is refused, and one of an upload found by its partial manifest
// alone is taken.
func TestKeptOnResume_KeepsTheChunkSize(t *testing.T) {
	none := func(string) bool { return false }
	only := func(flag string) func(string) bool { return func(f string) bool { return f == flag } }
	state := &resume.UploadState{UploadID: "u", StorageClass: "STANDARD", ChunkSizeMB: 5, ChunkSizeFixed: true}

	k, err := keptOnResume(state, resumeAsked{storageClass: "STANDARD", changed: none})
	require.NoError(t, err)
	assert.Equal(t, 5, k.chunkSizeMB, "upload --resume, which takes no --chunk-size-mb")

	k, err = keptOnResume(state, resumeAsked{by: resumeByCreate, storageClass: "STANDARD", changed: none})
	require.NoError(t, err)
	assert.Equal(t, 5, k.chunkSizeMB, "create upload --resume without --chunk-size-mb")

	_, err = keptOnResume(state, resumeAsked{by: resumeByCreate, storageClass: "STANDARD", changed: only("chunk-size-mb"),
		chunkSizeMB: 64})
	require.Error(t, err)
	assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
	assert.ErrorContains(t, err, "was started with --chunk-size-mb 5, and --chunk-size-mb is 64")
	assert.ErrorContains(t, err, ", or run it without --resume to start a new upload")

	// #1975 review (N1): a --chunk-size-mb 0 that is passed asks for adaptive
	// sizes, which aren't the upload's.
	_, err = keptOnResume(state, resumeAsked{by: resumeByCreate, storageClass: "STANDARD", changed: only("chunk-size-mb"),
		chunkSizeMB: 0})
	require.Error(t, err)
	assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
	assert.ErrorContains(t, err, "was started with --chunk-size-mb 5, and --chunk-size-mb is 0")

	k, err = keptOnResume(&resume.UploadState{UploadID: "u"}, resumeAsked{by: resumeByCreate, storageClass: "STANDARD",
		changed: only("chunk-size-mb"), chunkSizeMB: 64, noLocalState: true})
	require.NoError(t, err)
	assert.Equal(t, 64, k.chunkSizeMB, "found by its partial manifest alone, which records no size")
}

// TestWarnChunkSizeUnrecorded pins #1975 review (N2): a create upload
// --resume of an upload found by its partial manifest alone, which records no
// chunk size, packs the rest in adaptive sizes without --chunk-size-mb, so it
// warns that the chunks it stored are found only if it was packed so too. A
// local state records the size, a --chunk-size-mb names one, and an upload
// that stored no chunk has none to find.
func TestWarnChunkSizeUnrecorded(t *testing.T) {
	two := &manifest.Manifest{Chunks: []manifest.ChunkEntry{{S3Key: "a"}, {S3Key: "b"}}}
	one := &manifest.Manifest{Chunks: []manifest.ChunkEntry{{S3Key: "a"}}}
	for _, tc := range []struct {
		name    string
		found   createResumeFound
		flagSet bool
		want    string
	}{
		{"two chunks", createResumeFound{id: "u", partial: two}, false,
			"⚠️  Upload u has no local resume state here, and its partial manifest doesn't record the chunk size it was " +
				"started with, so the rest is packed in adaptive sizes. If it was started with --chunk-size-mb, the 2 " +
				"chunks it stored match none of this run's, and their files are stored again: pass the same " +
				"--chunk-size-mb to resume it\n"},
		{"one chunk", createResumeFound{id: "u", partial: one}, false, "the 1 chunk it stored matches none of this run's"},
		{"with --chunk-size-mb", createResumeFound{id: "u", partial: two}, true, ""},
		{"a local state", createResumeFound{id: "u", local: &resume.UploadState{UploadID: "u"}, partial: two}, false, ""},
		{"no chunk stored", createResumeFound{id: "u", partial: &manifest.Manifest{}}, false, ""},
		{"no partial manifest", createResumeFound{id: "u"}, false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var w bytes.Buffer
			tc.found.warnChunkSizeUnrecorded(&w, tc.flagSet)
			if tc.want == "" {
				assert.Empty(t, w.String())
				return
			}
			assert.Contains(t, w.String(), tc.want)
		})
	}
}
