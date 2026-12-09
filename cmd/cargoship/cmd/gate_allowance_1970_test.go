package cmd

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/pipeline"
	"github.com/scttfrdmn/cargoship/pkg/resume"
)

// TestResumeGateLoad pins the load the gate prices a resume on: the bytes
// left; a direct upload's files left as one object each, with no archive
// allowance; and a chunked upload's with the allowance for them (#1970).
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

	direct := resumeGateLoad(ctx, state(false))
	assert.InDelta(t, 2.0, direct.sizeGB, 1e-12, "the bytes left")
	assert.Equal(t, int64(2), direct.objects, "a direct upload's files left, one object each")
	assert.Zero(t, direct.members, "a direct upload archives nothing")

	// #1037: an --encrypt-manifest upload never uses direct mode.
	chunked := resumeGateLoad(ctx, state(true))
	assert.InDelta(t, 2.0, chunked.sizeGB, 1e-12)
	assert.Zero(t, chunked.objects, "chunks: the estimate's objects")
	assert.Equal(t, resumeMembers(src, 2), chunked.members, "the archive's allowance for the files left")

	gone := state(true)
	gone.CompletedFiles, gone.CompletedBytes = 5, 4<<30 // more than the scan found: nothing left
	assert.Equal(t, budgetLoad{members: pipeline.ArchiveMembers{LongestName: resumeMembers(src, 0).LongestName}},
		resumeGateLoad(ctx, gone))
}

// TestResumeMembers pins #1970: the gate prices a resume's files left, as
// many as its state counts, each with the longest member name a scan of its
// source finds, or, when the source can't be scanned, the longest a path can
// be.
func TestResumeMembers(t *testing.T) {
	src := t.TempDir()
	long := filepath.Join("deep", "er", "the-longest-name.bin")
	require.NoError(t, os.MkdirAll(filepath.Join(src, "deep", "er"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(src, long), []byte("a"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(src, "b"), []byte("b"), 0o600))

	assert.Equal(t, pipeline.ArchiveMembers{Files: 7, LongestName: len(filepath.ToSlash(src)) + 1 + len(filepath.ToSlash(long))},
		resumeMembers(src, 7), "the files left, with the source's longest member name")
	assert.Equal(t, pipeline.ArchiveMembers{Files: 7, LongestName: pipeline.UnknownMemberName},
		resumeMembers(filepath.Join(src, "missing"), 7), "a source that can't be scanned: the longest name a path can be")
}
