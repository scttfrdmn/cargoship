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

// swapAfterOpen is the search of the working directory, with an open that
// opens a path and then renames the file at swapIn over it, as someone who
// can write to the directory could between the check of a config file and
// its read.
func swapAfterOpen(t *testing.T, swapIn string) cwdSearch {
	t.Helper()
	s := theCwdSearch()
	s.open = func(p string, flag int) (*os.File, error) {
		f, err := os.OpenFile(p, flag, 0)
		if err != nil {
			return nil, err
		}
		require.NoError(t, os.Rename(swapIn, p))
		return f, nil
	}
	return s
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

	// #2709 review: O_NONBLOCK was on every candidate's open, so a config
	// in the home directory that is a FIFO, as a secrets or dotfile daemon
	// feeds, read as empty when the daemon hadn't written yet: the command
	// ran with no settings and no warning. It blocked until the data came
	// before, and does again. ResolveConfigFile doesn't open it at all.
	t.Run("a home FIFO is read in full, when its writer writes it", func(t *testing.T) {
		home, _ := isolate(t)
		p := filepath.Join(home, cwdConfigSuffix)
		require.NoError(t, unix.Mkfifo(p, 0o600))

		resolved := make(chan string, 1)
		go func() {
			got, _, _ := ResolveConfigFile("")
			resolved <- got
		}()
		select {
		case got := <-resolved:
			assert.Equal(t, p, got)
		case <-time.After(10 * time.Second):
			t.Fatal("ResolveConfigFile waited for the FIFO's writer")
		}

		wrote := make(chan error, 1)
		go func() { wrote <- writeFIFOLater(p, checkedConfig, 200*time.Millisecond) }()
		type found struct {
			cf  *ConfigFile
			err error
		}
		done := make(chan found, 1)
		go func() {
			cf, _, err := LoadConfigFile("")
			done <- found{cf, err}
		}()
		select {
		case got := <-done:
			require.NoError(t, got.err)
			require.NotNil(t, got.cf)
			require.NoError(t, got.cf.Err)
			assert.Equal(t, checkedConfig, string(got.cf.Data), "the FIFO read before its writer wrote")
		case <-time.After(10 * time.Second):
			t.Fatal("the read of the FIFO didn't return")
		}
		select {
		case err := <-wrote:
			assert.NoError(t, err)
		case <-time.After(5 * time.Second):
			t.Error("the FIFO's writer found no reader")
		}
	})
}

// writeFIFOLater writes text to the FIFO p after delay. Its open waits for a
// reader.
func writeFIFOLater(p, text string, delay time.Duration) error {
	time.Sleep(delay)
	f, err := os.OpenFile(p, os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	_, err = f.WriteString(text)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}
