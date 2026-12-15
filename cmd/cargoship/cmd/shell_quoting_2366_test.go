package cmd

import (
	"bufio"
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/scttfrdmn/cargoship/pkg/archivefs"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// newSpacedShell is newTestShell over a manifest whose paths hold spaces.
func newSpacedShell(t *testing.T) (*archiveShell, *bytes.Buffer) {
	t.Helper()
	m := &manifest.Manifest{
		Version: manifest.ManifestVersion, UploadID: "shell-test-2366", Bucket: "test-bucket",
		Files: []manifest.FileEntry{
			{Path: "my data/my file.txt", Size: 12, ModTime: time.Now(), S3Key: "shard-0/chunk-0.tar.zst"},
			{Path: "my data/it's.txt", Size: 3, ModTime: time.Now(), S3Key: "shard-0/chunk-0.tar.zst"},
			{Path: "plain.txt", Size: 5, ModTime: time.Now(), S3Key: "shard-0/chunk-0.tar.zst"},
		},
		TotalFiles: 3,
	}
	out := new(bytes.Buffer)
	return &archiveShell{
		vfs: archivefs.New(m), se: manifest.NewSelectiveExtractor(m, &noopS3Client{}, 0),
		s3URL: "s3://test-bucket/uploads/shell-test-2366", in: bufio.NewScanner(strings.NewReader("")), out: out,
	}, out
}

// TestShell_QuotedPathsWithSpaces pins #2366 item 2: the shell split a
// command on white space alone, so a path with a space named two files,
// neither of which exists: `stat "my data/my file.txt"` said `"my: no such
// file`. A line is split as a POSIX shell splits it, so quotes and a
// backslash keep a space in the word.
func TestShell_QuotedPathsWithSpaces(t *testing.T) {
	for _, line := range []string{
		`stat "my data/my file.txt"`,
		`stat 'my data/my file.txt'`,
		`stat my\ data/my\ file.txt`,
		`stat "my data"/'my file.txt'`,
		`stat "/my data/my file.txt"`,
	} {
		t.Run(line, func(t *testing.T) {
			sh, out := newSpacedShell(t)
			sh.dispatch(context.Background(), line)
			assert.Contains(t, out.String(), "Path:      my data/my file.txt", "%s", out)
			assert.NotContains(t, out.String(), "no such file")
		})
	}

	t.Run("a quote in a name", func(t *testing.T) {
		sh, out := newSpacedShell(t)
		sh.dispatch(context.Background(), `stat "my data/it's.txt"`)
		assert.Contains(t, out.String(), "Path:      my data/it's.txt", "%s", out)
	})

	t.Run("cd and ls", func(t *testing.T) {
		sh, out := newSpacedShell(t)
		sh.dispatch(context.Background(), `ls "my data"`)
		assert.Contains(t, out.String(), "my file.txt", "%s", out)
		out.Reset()
		sh.dispatch(context.Background(), `cd 'my data'`)
		assert.Empty(t, out.String())
		assert.Equal(t, "my data", sh.cwd)
		sh.dispatch(context.Background(), `stat "my file.txt"`)
		assert.Contains(t, out.String(), "Path:      my data/my file.txt", "%s", out)
	})

	t.Run("find takes a quoted pattern", func(t *testing.T) {
		sh, out := newSpacedShell(t)
		sh.dispatch(context.Background(), `find "my *.txt"`)
		assert.Contains(t, out.String(), "my data/my file.txt", "%s", out)
		assert.NotContains(t, out.String(), "plain.txt")
	})

	for line, want := range map[string]string{
		`stat "my data/my file.txt`: `unterminated " quote`,
		`stat 'my data/my file.txt`: `unterminated ' quote`,
		`stat my\`:                  "the line ends with a backslash",
	} {
		t.Run("refused: "+line, func(t *testing.T) {
			sh, out := newSpacedShell(t)
			assert.False(t, sh.dispatch(context.Background(), line))
			assert.Contains(t, out.String(), want)
			assert.NotContains(t, out.String(), "no such file", "the command isn't run")
		})
	}
}
