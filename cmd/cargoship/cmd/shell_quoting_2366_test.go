package cmd

import (
	"bufio"
	"bytes"
	"context"
	"runtime"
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

// posixBackslash skips t on Windows, where a backslash outside quotes is
// kept as written, as a path separator, not an escape (repl.SplitLine, the
// #2411 review's round 2).
func posixBackslash(t *testing.T, line string) {
	t.Helper()
	if runtime.GOOS == "windows" && strings.Contains(line, `\`) {
		t.Skip("on Windows a backslash outside quotes is kept as written")
	}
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
			posixBackslash(t, line)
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
			posixBackslash(t, line)
			sh, out := newSpacedShell(t)
			assert.False(t, sh.dispatch(context.Background(), line))
			assert.Contains(t, out.String(), want)
			assert.NotContains(t, out.String(), "no such file", "the command isn't run")
		})
	}
}

// TestShell_ANameWithASpaceAtEitherEnd pins the rest of #2366 item 2: with
// quoting in place, a quoted name that begins or ends with a space still
// named another file, as VirtualFS.Resolve trimmed it, and the shell trimmed
// a line before splitting it, so `trail.txt\ ` lost its escaped space. A
// name is now looked up as written.
func TestShell_ANameWithASpaceAtEitherEnd(t *testing.T) {
	newShell := func(t *testing.T, input string) (*archiveShell, *bytes.Buffer) {
		t.Helper()
		m := &manifest.Manifest{
			Version: manifest.ManifestVersion, UploadID: "shell-test-2366-ends", Bucket: "test-bucket",
			Files: []manifest.FileEntry{
				{Path: "lead.txt", Size: 1, ModTime: time.Now(), S3Key: "shard-0/chunk-0.tar.zst"},
				{Path: " lead.txt", Size: 2, ModTime: time.Now(), S3Key: "shard-0/chunk-0.tar.zst"},
				{Path: "trail.txt", Size: 3, ModTime: time.Now(), S3Key: "shard-0/chunk-0.tar.zst"},
				{Path: "trail.txt ", Size: 4, ModTime: time.Now(), S3Key: "shard-0/chunk-0.tar.zst"},
			},
			TotalFiles: 4,
		}
		out := new(bytes.Buffer)
		return &archiveShell{
			vfs: archivefs.New(m), se: manifest.NewSelectiveExtractor(m, &noopS3Client{}, 0),
			s3URL: "s3://test-bucket/uploads/shell-test-2366-ends", in: bufio.NewScanner(strings.NewReader(input)), out: out,
		}, out
	}
	// pathLine is stat's Path line, as printed, of the file it found.
	pathLine := func(out string) string {
		for _, l := range strings.Split(out, "\n") {
			if p, ok := strings.CutPrefix(l, "  Path:      "); ok {
				return p
			}
		}
		return "(no Path line in " + out + ")"
	}

	for line, want := range map[string]string{
		`stat " lead.txt"`:   " lead.txt",
		`stat '/ lead.txt'`:  " lead.txt",
		`stat \ lead.txt`:    " lead.txt",
		`stat "trail.txt "`:  "trail.txt ",
		`stat 'trail.txt '`:  "trail.txt ",
		`stat "trail.txt"\ `: "trail.txt ",
		`stat lead.txt`:      "lead.txt",
		`stat trail.txt`:     "trail.txt",
	} {
		t.Run(line, func(t *testing.T) {
			posixBackslash(t, line)
			sh, out := newShell(t, "")
			sh.dispatch(context.Background(), line)
			assert.Equal(t, want, pathLine(out.String()))
		})
	}

	t.Run("a line that ends with an escaped space", func(t *testing.T) {
		posixBackslash(t, `\`)
		sh, out := newShell(t, "stat trail.txt\\ \n  stat \" lead.txt\"  \nexit\n")
		assert.NoError(t, sh.run(context.Background()))
		assert.Contains(t, out.String(), "  Path:      trail.txt \n", "%s", out)
		assert.Contains(t, out.String(), "  Path:       lead.txt\n", "white space around a line is still dropped: %s", out)
		assert.NotContains(t, out.String(), "ends with a backslash")
	})
}
