package noatime

import (
	"io"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func writeFile(t *testing.T, body string) (dir, name string) {
	t.Helper()
	dir = t.TempDir()
	name = "f.txt"
	require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600))
	return dir, name
}

func readAll(t *testing.T, f *os.File, err error) string {
	t.Helper()
	require.NoError(t, err)
	defer func() { _ = f.Close() }()
	b, err := io.ReadAll(f)
	require.NoError(t, err)
	return string(b)
}

func TestOpenAndOpenInRootRead(t *testing.T) {
	dir, name := writeFile(t, "cargoship-test noatime")
	f, err := Open(filepath.Join(dir, name))
	assert.Equal(t, "cargoship-test noatime", readAll(t, f, err))

	root, err := os.OpenRoot(dir)
	require.NoError(t, err)
	defer func() { _ = root.Close() }()
	f, err = OpenInRoot(root, name)
	assert.Equal(t, "cargoship-test noatime", readAll(t, f, err))

	_, err = OpenInRoot(root, "../escape")
	assert.Error(t, err, "the root still confines the open")
	_, err = Open(filepath.Join(dir, "missing"))
	assert.ErrorIs(t, err, os.ErrNotExist)
}

// TestOpenFlagFallback pins the fallback: Linux refuses O_NOATIME with EPERM
// on a file the process doesn't own (and has no CAP_FOWNER for), and the file
// must then still be read, as os.Open reads it. Any other error is returned
// as it is, without a second open.
func TestOpenFlagFallback(t *testing.T) {
	dir, name := writeFile(t, "cargoship-test fallback")
	path := filepath.Join(dir, name)
	const noAtime = 0x40000
	tests := []struct {
		name      string
		noAtime   int
		flagErr   error // what an open with the flag returns
		wantFlags []int
		wantErr   error
	}{
		{"flag granted", noAtime, nil, []int{noAtime}, nil},
		{"flag refused", noAtime, syscall.EPERM, []int{noAtime, 0}, nil},
		{"other error", noAtime, syscall.ENOENT, []int{noAtime}, syscall.ENOENT},
		{"no flag on this platform", 0, nil, []int{0}, nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var flags []int
			f, err := open(tc.noAtime, func(flag int) (*os.File, error) {
				flags = append(flags, flag)
				if flag != 0 && tc.flagErr != nil {
					return nil, &os.PathError{Op: "open", Path: path, Err: tc.flagErr}
				}
				return os.Open(path)
			})
			assert.Equal(t, tc.wantFlags, flags)
			if tc.wantErr != nil {
				assert.ErrorIs(t, err, tc.wantErr)
				assert.Nil(t, f)
				return
			}
			assert.Equal(t, "cargoship-test fallback", readAll(t, f, err))
		})
	}
}
