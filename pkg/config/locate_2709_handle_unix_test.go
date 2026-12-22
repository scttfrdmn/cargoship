//go:build unix

package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// Two config files the handle tests put at ./.cargoship.yaml: one the
// working directory's config may be, and one others can write to.
const (
	checkedConfig   = "aws:\n  region: us-east-1\n"
	writableConfig  = "aws:\n  region: eu-north-1\n"
	cwdConfigSuffix = ".cargoship.yaml"
)

// plantConfig writes text at p with mode, whatever the umask.
func plantConfig(t *testing.T, p, text string, mode os.FileMode) {
	t.Helper()
	require.NoError(t, os.WriteFile(p, []byte(text), 0o600))
	require.NoError(t, os.Chmod(p, mode))
}

// swapAfterOpen is an opener that opens a path and then renames the file
// at swapIn over it, as someone who can write to the directory could
// between the check of a config file and its read.
func swapAfterOpen(t *testing.T, swapIn string) func(string) (*os.File, error) {
	t.Helper()
	return func(p string) (*os.File, error) {
		f, err := os.Open(p)
		if err != nil {
			return nil, err
		}
		require.NoError(t, os.Rename(swapIn, p))
		return f, nil
	}
}

// TestLoadConfigFile_ReadsTheHandleItChecked pins the #2709 review: the
// search checked a working-directory config file's owner and mode by its
// path and every reader then read the path again, so a file renamed over
// it in between, one others can write to, was read. The search now opens
// each candidate once, checks the open handle, and reads the bytes from it.
func TestLoadConfigFile_ReadsTheHandleItChecked(t *testing.T) {
	t.Run("a file others can write to, put at the path after the open, is not read", func(t *testing.T) {
		_, cwd := isolate(t)
		p := filepath.Join(cwd, cwdConfigSuffix)
		plantConfig(t, p, checkedConfig, 0o600)
		swapIn := filepath.Join(t.TempDir(), "swap.yaml")
		plantConfig(t, swapIn, writableConfig, 0o666)

		cf, w, err := findConfigFile("", swapAfterOpen(t, swapIn), true)
		require.NoError(t, err)
		require.NotNil(t, cf)
		assert.Empty(t, w)
		require.NoError(t, cf.Err)
		assert.Equal(t, checkedConfig, string(cf.Data), "the bytes are not those of the file that was checked")
		data, err := os.ReadFile(p)
		require.NoError(t, err)
		require.Equal(t, writableConfig, string(data), "the swap didn't happen")

		s, err := cf.Settings()
		require.NoError(t, err)
		assert.Equal(t, "us-east-1", s.Region)
		v := viper.New()
		require.NoError(t, cf.ReadInto(v))
		assert.Equal(t, "us-east-1", v.GetString("aws.region"), "viper read the path again")
	})

	t.Run("a file others can write to, opened, is refused whatever is at the path", func(t *testing.T) {
		_, cwd := isolate(t)
		p := filepath.Join(cwd, cwdConfigSuffix)
		plantConfig(t, p, writableConfig, 0o666)
		swapIn := filepath.Join(t.TempDir(), "swap.yaml")
		plantConfig(t, swapIn, checkedConfig, 0o600)

		cf, w, err := findConfigFile("", swapAfterOpen(t, swapIn), true)
		require.NoError(t, err)
		assert.Nil(t, cf, "the file that was read is not the one that was checked")
		assert.Contains(t, w, "(mode 0666)")
	})

	// The search opens a candidate before it checks it, so the open must
	// not block: a FIFO someone else put in a directory others can write
	// to hung every command run there until something wrote to it.
	t.Run("a FIFO is skipped, and doesn't block the search", func(t *testing.T) {
		_, cwd := isolate(t)
		p := filepath.Join(cwd, cwdConfigSuffix)
		require.NoError(t, unix.Mkfifo(p, 0o600))
		type found struct {
			cf  *ConfigFile
			w   string
			err error
		}
		done := make(chan found, 1)
		go func() {
			cf, w, err := LoadConfigFile("")
			done <- found{cf, w, err}
		}()
		select {
		case got := <-done:
			require.NoError(t, got.err)
			assert.Nil(t, got.cf)
			assert.Contains(t, got.w, "it isn't a regular file")
		case <-time.After(10 * time.Second):
			if f, err := os.OpenFile(p, os.O_WRONLY|unix.O_NONBLOCK, 0); err == nil {
				_ = f.Close() // lets the open return
			}
			t.Fatal("the search blocked in the open of a FIFO")
		}
	})
}
