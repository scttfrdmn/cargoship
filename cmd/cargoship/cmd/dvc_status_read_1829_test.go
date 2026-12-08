package cmd

import (
	"bytes"
	"errors"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/stretchr/testify/assert"
)

// TestOpenedFileStatus_AReadErrorIsUnreadable pins the branch #1829 found
// unpinned: a read of an opened file that fails is "cannot compare
// (unreadable)", with why, not "missing" (the file is there) and not a
// comparison. A read error after a successful open is hard to make on a real
// file, so the reader is one that fails.
func TestOpenedFileStatus_AReadErrorIsUnreadable(t *testing.T) {
	var said bytes.Buffer
	status := openedFileStatus(&said, "data/f.txt", iotest.ErrReader(errors.New("cargoship-test 1829: input/output error")),
		"0123456789abcdef0123456789abcdef")
	assert.Equal(t, statusUnreadable, status)
	assert.Equal(t, "warning: dvc status: can't read data/f.txt: cargoship-test 1829: input/output error\n", said.String())

	said.Reset()
	assert.Equal(t, "cannot compare (no checksum)", openedFileStatus(&said, "data/f.txt",
		iotest.ErrReader(errors.New("unread")), ""), "with no checksum the file isn't read")
	assert.Empty(t, said.String())
}

// TestNotRegularSummary is dvc status's one line about the files it didn't
// compare because they aren't regular files (#1829).
func TestNotRegularSummary(t *testing.T) {
	assert.Empty(t, notRegularSummary(0))
	for n, starts := range map[int]string{
		1: "warning: dvc status: 1 file isn't a regular file, so it wasn't compared. dvc status",
		3: "warning: dvc status: 3 files aren't regular files, so they weren't compared. dvc status",
	} {
		line := notRegularSummary(n)
		assert.True(t, strings.HasPrefix(line, starts), line)
		assert.Contains(t, line, "follows no symbolic link")
		assert.Equal(t, 1, strings.Count(line, "\n"), "one line")
		assert.True(t, strings.HasSuffix(line, "\n"))
	}
}
