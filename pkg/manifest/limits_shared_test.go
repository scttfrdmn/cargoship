package manifest

import (
	"archive/tar"
	"bytes"
	"errors"
	"io"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// closeCounter is a body that counts its Close calls.
type closeCounter struct {
	io.Reader
	closed int
}

func (c *closeCounter) Close() error { c.closed++; return nil }

// TestLimitedBody_Shared pins the one bounded reader restore and deep verify
// share (#1163): over max fails and stays failed; exactly max is a clean EOF;
// short of min fails with short's error; Close reaches a body that closes.
func TestLimitedBody_Shared(t *testing.T) {
	over := &limitedBody{r: bytes.NewReader(make([]byte, 10)), max: 8, what: "obj"}
	_, err := io.Copy(io.Discard, over)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "obj exceeds safety limit of 8 bytes (CSH-SEC-003)")
	n, err := over.Read(make([]byte, 4))
	assert.Zero(t, n)
	require.Error(t, err, "it stays failed")

	exact := &limitedBody{r: bytes.NewReader(make([]byte, 8)), max: 8, min: 8, what: "obj",
		short: func(int64) error { return errors.New("short") }}
	got, err := io.Copy(io.Discard, exact)
	require.NoError(t, err)
	assert.Equal(t, int64(8), got)

	errShort := errors.New("truncated")
	var gotShort int64
	short := &limitedBody{r: bytes.NewReader(make([]byte, 5)), max: 8, min: 8, what: "obj",
		short: func(got int64) error { gotShort = got; return errShort }}
	_, err = io.Copy(io.Discard, short)
	require.ErrorIs(t, err, errShort)
	assert.Equal(t, int64(5), gotShort)

	noShort := &limitedBody{r: bytes.NewReader(make([]byte, 5)), max: 8, min: 8, what: "obj"}
	_, err = io.Copy(io.Discard, noShort)
	assert.NoError(t, err, "without short, min is not enforced")

	body := &closeCounter{Reader: bytes.NewReader(nil)}
	require.NoError(t, (&limitedBody{r: body}).Close())
	assert.Equal(t, 1, body.closed, "Close reaches the body")
	assert.NoError(t, (&limitedBody{r: bytes.NewReader(nil)}).Close(), "a body that doesn't close is fine")
}

// TestMemberSizeMismatch pins the one member-size rule restore and deep verify
// share (#1163): a split part's member holds its Length, any other entry's its
// Size.
func TestMemberSizeMismatch(t *testing.T) {
	whole := &FileEntry{Path: "a", Size: 10}
	part := &FileEntry{Path: "b", Size: 100, Length: 40, TotalParts: 3, PartIndex: 1}
	assert.Empty(t, memberSizeMismatch(10, whole))
	assert.Empty(t, memberSizeMismatch(40, part))
	assert.Equal(t, "the archive holds 11 bytes but the manifest records 10 "+
		"(the file changed while it was being uploaded, or the chunk is corrupt)", memberSizeMismatch(11, whole))
	assert.Contains(t, memberSizeMismatch(100, part), "the archive holds 100 bytes but the manifest records 40")

	require.NoError(t, checkMemberSize(&tar.Header{Size: 40}, part, "chunk-0.tar.zst"))
	err := checkMemberSize(&tar.Header{Size: 9}, whole, "chunk-0.tar.zst")
	require.Error(t, err)
	assert.Equal(t, `a in chunk "chunk-0.tar.zst": `+memberSizeMismatch(9, whole), err.Error())
}
