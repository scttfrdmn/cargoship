package cmd

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestResumeGateLoad pins the load the gate prices a resume on: the bytes
// left; a direct upload's files left as one object each, with no archive
// allowance; and a chunked upload's with the allowance for them (#1970), at
// the frame size its state recorded (#2097 review, L2). And Q4: what is left
// is what its state counts, or, when the source has grown since, what a scan
// of it finds beyond what is stored.
func TestResumeGateLoad(t *testing.T) {
	src := t.TempDir()
	for _, name := range []string{"a.bin", "b.bin", "c.bin"} {
		require.NoError(t, os.WriteFile(filepath.Join(src, name), []byte("data"), 0o600))
	}
	state := func(encrypt bool) *resume.UploadState {
		return &resume.UploadState{SourceDir: src, TotalFiles: 3, CompletedFiles: 1, TotalBytes: 3 << 30, CompletedBytes: 1 << 30,
			EncryptManifest: encrypt}
	}
	ctx := context.Background()
	scanned, err := manifest.ScanLocalFiles(src)
	require.NoError(t, err)

	direct := resumeGateLoad(ctx, state(false))
	assert.InDelta(t, 2.0, direct.sizeGB, 1e-12, "the bytes left")
	assert.Equal(t, int64(2), direct.objects, "a direct upload's files left, one object each")
	assert.Zero(t, direct.members, "a direct upload archives nothing")

	// #1037: an --encrypt-manifest upload never uses direct mode.
	chunked := resumeGateLoad(ctx, state(true))
	assert.InDelta(t, 2.0, chunked.sizeGB, 1e-12)
	assert.Zero(t, chunked.objects, "chunks: the estimate's objects")
	want := resumeMembers(src, scanned, nil, 2)
	want.FrameSize = pipeline.DefaultFrameSize // a state with no settings: the defaults
	assert.Equal(t, want, chunked.members, "the archive's allowance for the files left")

	small := state(true)
	small.Settings = &resume.UploadSettings{FrameSize: 16} // as v0.49.x recorded --frame-size 16 (#1627)
	assert.Equal(t, int64(16), resumeGateLoad(ctx, small).members.FrameSize, "the frames the resume will cut")

	gone := state(true)
	gone.CompletedFiles, gone.CompletedBytes = 5, 4<<30 // more than the scan found: nothing left
	assert.Equal(t, budgetLoad{members: pipeline.ArchiveMembers{LongestName: resumeMembers(src, scanned, nil, 0).LongestName,
		FrameSize: pipeline.DefaultFrameSize}}, resumeGateLoad(ctx, gone))

	// Q4: the source grew since the interruption, by 5 files of 4 bytes.
	grown := t.TempDir()
	for _, name := range []string{"a", "b", "c", "d", "e", "f", "g", "h"} {
		require.NoError(t, os.WriteFile(filepath.Join(grown, name), []byte("data"), 0o600))
	}
	for _, encrypt := range []bool{false, true} {
		s := &resume.UploadState{SourceDir: grown, TotalFiles: 3, CompletedFiles: 1, TotalBytes: 12, CompletedBytes: 4,
			EncryptManifest: encrypt}
		load := resumeGateLoad(ctx, s)
		assert.InDelta(t, 28.0/(1<<30), load.sizeGB, 1e-15, "the 32 bytes scanned, less the 4 stored: not the state's 8")
		if encrypt {
			assert.Equal(t, int64(7), load.members.Files, "the 8 files scanned, less the 1 stored: not the state's 2")
			continue
		}
		assert.Equal(t, int64(7), load.objects, "a direct upload's: the 8 files scanned, less the 1 stored")
	}
}

// TestResumeMembers pins #1970: the gate prices a resume's files left, as
// many as its state counts, each with the longest member name a scan of its
// source finds, at the most, as the state doesn't say which they are; or,
// when the source can't be scanned, with the longest a path can be.
func TestResumeMembers(t *testing.T) {
	src := t.TempDir()
	long := filepath.Join("deep", "er", "the-longest-name.bin")
	require.NoError(t, os.MkdirAll(filepath.Join(src, "deep", "er"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(src, long), []byte("a"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(src, "b"), []byte("b"), 0o600))
	scanned, err := manifest.ScanLocalFiles(src)
	require.NoError(t, err)

	assert.Equal(t, pipeline.ArchiveMembers{Files: 7, LongestName: len(filepath.ToSlash(src)) + 1 + len(filepath.ToSlash(long))},
		resumeMembers(src, scanned, nil, 7), "the files left, with the source's longest member name")
	assert.Equal(t, pipeline.ArchiveMembers{Files: 7, LongestName: pipeline.UnknownMemberName},
		resumeMembers(src, nil, os.ErrNotExist, 7), "a source that can't be scanned: the longest name a path can be")
}

// TestGateMembers pins #2097 review, L3: a direct upload, which stores each
// file as it is, gets no archive allowance; a chunked one gets its files'
// members, at the frame size it runs with (L2).
func TestGateMembers(t *testing.T) {
	files := []manifest.FileInfo{{Path: "a", Size: 1}, {Path: "b/c", Size: 600}}
	cfg := &pipeline.PipelineConfig{FrameSize: 1 << 20}
	assert.Zero(t, gateMembers(2, cfg, "/src", files), "direct: none")
	want := pipeline.ArchiveMembersOf("/src", files)
	want.FrameSize = 1 << 20
	assert.Equal(t, want, gateMembers(0, cfg, "/src", files), "chunked: its files', at its frame size")
	assert.Positive(t, want.Allowance(601))
	assert.Equal(t, pipeline.ArchiveMembers{}, gateMembers(0, nil, "/src", nil), "no files, no config")
}
