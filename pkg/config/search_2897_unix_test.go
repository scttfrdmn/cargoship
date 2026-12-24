//go:build unix

package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestLoadConfigSearch_NamesEachFilePassedOver pins #2897: config --validate
// needs the files the search found and didn't read one by one, to count
// each, where LoadConfigFile gives one warning that joins them. Each skipped
// file in the working directory (#2709) is named by its absolute path, and
// the warnings joined are LoadConfigFile's, pinned or not.
func TestLoadConfigSearch_NamesEachFilePassedOver(t *testing.T) {
	_, cwd := isolate(t)
	for _, name := range []string{".cargoship.yaml", ".cargoship.yml"} {
		touch(t, filepath.Join(cwd, name))
		require.NoError(t, os.Chmod(filepath.Join(cwd, name), 0o666))
	}
	t.Cleanup(UnpinConfigFile)
	for _, pin := range []bool{false, true} {
		if pin {
			_, _, err := PinConfigFile("")
			require.NoError(t, err)
		}
		s, err := LoadConfigSearch("")
		require.NoError(t, err)
		assert.Nil(t, s.File)
		require.Len(t, s.PassedOver, 2, "pinned: %t", pin)
		var joined []string
		for i, name := range []string{".cargoship.yaml", ".cargoship.yml"} {
			abs, err := filepath.Abs(name)
			require.NoError(t, err)
			p := s.PassedOver[i]
			assert.Equal(t, abs, p.Path)
			assert.True(t, p.Skipped)
			assert.True(t, strings.HasPrefix(p.Warning, "skipping "+abs+": "), p.Warning)
			joined = append(joined, p.Warning)
		}
		_, w, err := LoadConfigFile("")
		require.NoError(t, err)
		assert.Equal(t, strings.Join(joined, "; "), w, "pinned: %t", pin)
	}
	UnpinConfigFile()

	t.Run("another format is passed over, not skipped", func(t *testing.T) {
		home, _ := isolate(t)
		toml := filepath.Join(home, ".cargoship.toml")
		touch(t, toml)
		s, err := LoadConfigSearch("")
		require.NoError(t, err)
		require.Len(t, s.PassedOver, 1)
		assert.Equal(t, toml, s.PassedOver[0].Path)
		assert.False(t, s.PassedOver[0].Skipped)
		assert.Contains(t, s.PassedOver[0].Warning, "ignoring "+toml+": ")
	})

	t.Run("a file named is passed over by no search", func(t *testing.T) {
		_, cwd := isolate(t)
		p := filepath.Join(cwd, ".cargoship.yaml")
		touch(t, p)
		require.NoError(t, os.Chmod(p, 0o666))
		s, err := LoadConfigSearch(p)
		require.NoError(t, err)
		require.NotNil(t, s.File)
		assert.Equal(t, p, s.File.Path)
		assert.Empty(t, s.PassedOver)
	})
}
