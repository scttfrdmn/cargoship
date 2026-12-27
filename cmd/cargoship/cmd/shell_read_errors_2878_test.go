package cmd

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/scttfrdmn/cargoship/pkg/archivefs"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// shellServing2878 is a test shell whose README.md is body, read from S3 as
// it is.
func shellServing2878(t *testing.T, body string) (*archiveShell, *bytes.Buffer) {
	t.Helper()
	m := buildShellManifest()
	for i := range m.Files {
		if m.Files[i].Path == "README.md" {
			m.Files[i].Size = int64(len(body))
		}
	}
	sh, out := newTestShell(t, "")
	sh.vfs = archivefs.New(m)
	sh.se = manifest.NewSelectiveExtractor(m, &servesFile2661{body: []byte(body)}, 0)
	return sh, out
}

// failsFirstWrite2878 is a shell's output whose first Write fails, as a
// closed pipe's does, and which takes every Write after it. It is an
// io.Writer alone, so a copy to it writes.
type failsFirstWrite2878 struct {
	buf    bytes.Buffer
	failed bool
}

func (w *failsFirstWrite2878) Write(p []byte) (int, error) {
	if !w.failed {
		w.failed = true
		return 0, errors.New("cargoship-test 2878: the write failed")
	}
	return w.buf.Write(p)
}

// TestShell_HeadShowsALongFirstLine pins #2878's first half: head read lines
// with a bufio.Scanner, whose default token cap is 64 KiB, so a file whose
// first line is longer, as minified JSON is, printed nothing, and no error.
// head shows it now, and later lines too; a CR before a newline is dropped,
// as before, and a last line without a newline is ended with one.
func TestShell_HeadShowsALongFirstLine(t *testing.T) {
	long := strings.Repeat("x", 100<<10)
	for _, tt := range []struct{ name, body, cmd, want string }{
		{"a first line over 64 KiB", long + "\nsecond\nthird\n", "head README.md 2", long + "\nsecond\n"},
		{"one long line, no newline", long, "head README.md", long + "\n"},
		{"one long line, no newline, ending partway through the buffer", long + "yz", "head README.md", long + "yz\n"},
		{"CRLF", "a\r\nb\r\nc\r\n", "head README.md 2", "a\nb\n"},
		{"a CRLF across the reader's buffer", strings.Repeat("x", 4095) + "\r\nb\n", "head README.md",
			strings.Repeat("x", 4095) + "\nb\n"},
		{"a CR alone is kept", "a\rb\nc\n", "head README.md 1", "a\rb\n"},
		{"fewer lines than asked", "a\n\nb", "head README.md", "a\n\nb\n"},
		{"an empty file", "", "head README.md", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			sh, out := shellServing2878(t, tt.body)
			sh.dispatch(context.Background(), tt.cmd)
			if got := out.String(); len(tt.want) > 1<<10 {
				// testify can't show a diff of a line this long.
				assert.Equal(t, len(tt.want), len(got), "bytes written: %.80q", got)
				assert.True(t, got == tt.want, "the file's lines, %d bytes", len(tt.want))
			} else {
				assert.Equal(t, tt.want, got)
			}
		})
	}
}

// TestShell_CatAndHeadSayAReadOrWriteError pins #2878's second half: cat and
// head kept the error of their read or write in the outcome a caught signal
// reports, and printed it only then, so a cat or a head that failed said
// nothing. They say it now.
func TestShell_CatAndHeadSayAReadOrWriteError(t *testing.T) {
	for _, verb := range []string{"cat", "head"} {
		t.Run(verb, func(t *testing.T) {
			sh, _ := shellServing2878(t, "cargoship-test 2878\n")
			out := &failsFirstWrite2878{}
			sh.out = out
			sh.dispatch(context.Background(), verb+" README.md")
			assert.Equal(t, verb+": README.md: cargoship-test 2878: the write failed\n", out.buf.String())
			assert.False(t, sh.ended, "no signal: the shell goes on")
		})
	}
}
