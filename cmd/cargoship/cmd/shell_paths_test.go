package cmd

import (
	"bufio"
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/archivefs"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// absoluteShell builds a shell over a manifest shaped like a real upload's:
// absolute source paths under SourcePath.
func absoluteShell(t *testing.T) (*archiveShell, *bytes.Buffer) {
	t.Helper()
	m := &manifest.Manifest{Version: manifest.ManifestVersion, UploadID: "abs", Bucket: "b",
		SourcePath: "/home/u/data",
		Files: []manifest.FileEntry{
			{Path: "/home/u/data/top.txt", Size: 4, S3Key: "uploads/abs/shard-0/chunk-0.tar.zst"},
			{Path: "/home/u/data/sub/nested.txt", Size: 7, S3Key: "uploads/abs/shard-0/chunk-0.tar.zst"},
		}}
	view, paths := shellView(m)
	out := new(bytes.Buffer)
	return &archiveShell{
		vfs:   archivefs.New(view),
		paths: paths,
		se:    manifest.NewSelectiveExtractor(m, &noopS3Client{}, 0),
		in:    bufio.NewScanner(strings.NewReader("")),
		out:   out,
	}, out
}

func TestShellView_DatasetRelative(t *testing.T) {
	sh, _ := absoluteShell(t)
	assert.Equal(t, "/home/u/data/sub/nested.txt", sh.manifestPath("sub/nested.txt"))
	assert.Equal(t, "not/recorded", sh.manifestPath("not/recorded"), "an unknown path passes through")
	require.NotNil(t, sh.vfs.Stat("sub/nested.txt"))
	assert.True(t, sh.vfs.IsDir("sub"))
}

// TestShell_LsRootOfAbsoluteManifest: ls with no argument indexed args[0] when
// the root listed nothing, which it always did for a real upload (#983).
func TestShell_LsRootOfAbsoluteManifest(t *testing.T) {
	sh, out := absoluteShell(t)
	assert.NotPanics(t, func() { sh.dispatch(context.Background(), "ls") })
	assert.Contains(t, out.String(), "top.txt")
	assert.Contains(t, out.String(), "sub/")

	empty, eout := newTestShell(t, "")
	empty.cwd = "no/such/dir"
	assert.NotPanics(t, func() { empty.dispatch(context.Background(), "ls") })
	assert.Contains(t, eout.String(), "no such file or directory")
}

// TestShell_GetAndCatReportFailures: a file that fails to restore is named,
// with the reason, by get, cat and head.
func TestShell_GetAndCatReportFailures(t *testing.T) {
	// The shell splits a line on white space, so get's destination is
	// relative: a temp directory's path can hold a space.
	t.Chdir(t.TempDir())
	for _, line := range []string{"get sub/nested.txt restored", "cat sub/nested.txt", "head sub/nested.txt"} {
		sh, out := absoluteShell(t)
		sh.dispatch(context.Background(), line)
		assert.Contains(t, out.String(), "sub/nested.txt: failed to restore", "%s", line)
		assert.Contains(t, out.String(), "no S3 in tests", "%s: the reason must be shown", line)
		assert.NotContains(t, out.String(), "Restored →", "%s", line)
	}
}

func TestFailureReasons(t *testing.T) {
	assert.Equal(t, "no reason was recorded", failureReasons(&manifest.RestoreStats{Failed: 1}))
	assert.Equal(t, "a; b", failureReasons(&manifest.RestoreStats{Failed: 2, Errors: []string{"a", "b"}}))
}
