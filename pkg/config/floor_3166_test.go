package config

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/floor"
)

// v057Config is a config file as v0.57.0 read it: keys, and no format floor.
const v057Config = "# my settings\naws:\n  region: eu-west-1\nsecurity:\n  require_encryption: true\n"

// TestConfigFile_RefusedWithoutTheFormatFloor pins #3166 for config files:
// one that sets a key but not the format floor, as every file v0.57.0 read,
// is refused by every reader with the one message, after the file's path,
// and no writer writes into it: it is left byte for byte as it was. One
// that sets no key needs no floor. A writer's file carries the floor line,
// first, and reads back. A later floor is a later release's; the key is
// matched in any case, as the readers fold case.
func TestConfigFile_RefusedWithoutTheFormatFloor(t *testing.T) {
	keys := map[string]string{"aws.profile": "work"}
	// #3166 review round 6: with a config file's way on, once, and not a
	// manifest's, to upload it again.
	refusal := func(path string) string {
		return path + ": " + floor.Message + "; add the top-level line `format_floor: v0.58` to it"
	}
	readers := []struct {
		name string
		read func(t *testing.T, path string) error
		want func(path string) string // the exact error text
	}{
		{"ParseFileSettings", func(t *testing.T, path string) error {
			data, err := os.ReadFile(path) // #nosec G304 -- the test's own file
			require.NoError(t, err)
			_, err = ParseFileSettings(path, data)
			return err
		}, refusal},
		{"ReadFileSettings", func(_ *testing.T, path string) error { _, err := ReadFileSettings(path); return err }, refusal},
		{"LoadFileSettings", func(_ *testing.T, path string) error { _, err := LoadFileSettings(path); return err }, refusal},
		{"CheckConfigFile", func(_ *testing.T, path string) error { return CheckConfigFile(path) },
			func(path string) string { return ErrUnreadableConfig.Error() + ": " + refusal(path) }},
		{"ConfigFile.ReadInto, viper's read", func(t *testing.T, path string) error {
			cf, _, err := LoadConfigFile(path)
			require.NoError(t, err)
			require.NotNil(t, cf)
			return cf.ReadInto(viper.New())
		}, refusal},
		{"Manager.ReadConfig", func(_ *testing.T, path string) error { return NewManager().ReadConfig(path) },
			func(path string) string { return "failed to read config file " + path + ": " + refusal(path) }},
		{"Manager.LoadConfig", func(_ *testing.T, path string) error { return NewManager().LoadConfig(path) },
			func(path string) string { return "failed to read config file " + path + ": " + refusal(path) }},
		{"ReadConfigFile", func(_ *testing.T, path string) error { _, err := ReadConfigFile(path); return err }, refusal},
	}
	// unread is whether the writer writes keys CargoShip doesn't read, so
	// the file it writes is refused for them (#3171), not for the floor.
	writers := []struct {
		name   string
		write  func(t *testing.T, path string) error
		unread bool
	}{
		{"WriteConfigKeys", func(_ *testing.T, path string) error { _, err := WriteConfigKeys(path, keys, ""); return err }, false},
		{"WriteKeys, setup's", func(t *testing.T, path string) error {
			_, cf, err := LoadWriteTarget(path)
			require.NoError(t, err)
			require.NotNil(t, cf)
			_, err = cf.WriteKeys(keys, "")
			return err
		}, false},
		{"WriteConfigSections", func(_ *testing.T, path string) error {
			_, err := WriteConfigSections(path, &Config{AWS: AWSConfig{Region: "ap-south-1"}}, []string{"aws"})
			return err
		}, true},
	}
	// readsBack checks the file w wrote reads, or, when w writes keys
	// CargoShip doesn't read, is refused for them and not for the floor.
	readsBack := func(t *testing.T, w string, unread bool, path string) {
		t.Helper()
		_, err := ReadFileSettings(path)
		if !unread {
			assert.NoError(t, err, w)
			return
		}
		assert.NotErrorIs(t, err, floor.ErrBelow, w)
		assert.ErrorContains(t, err, "aws.max_retries", w)
	}
	// file writes text as the config file at the path a run reads, and
	// returns that path.
	file := func(t *testing.T, text string) string {
		t.Helper()
		home, _ := isolate(t)
		t.Cleanup(UnpinConfigFile)
		path := filepath.Join(home, ".cargoship.yaml")
		require.NoError(t, os.WriteFile(path, []byte(text), 0o600))
		return path
	}

	for _, r := range readers {
		t.Run(r.name+" refuses v0.57.0's config", func(t *testing.T) {
			path := file(t, v057Config)
			err := r.read(t, path)
			require.ErrorIs(t, err, floor.ErrBelow)
			assert.Equal(t, r.want(path), err.Error())
			assert.NotContains(t, err.Error(), "upload it again")
		})
		t.Run(r.name+" refuses a later floor's config", func(t *testing.T) {
			err := r.read(t, file(t, "format_floor: v0.59\n"+v057Config))
			require.ErrorIs(t, err, floor.ErrNewer)
			assert.NotErrorIs(t, err, floor.ErrBelow)
		})
		for name, text := range map[string]string{
			"an empty file":                           "",
			"a file of only comments":                 "# nothing set\n# aws:\n#   region: x\n",
			"this release's":                          FloorLine + "\n" + v057Config,
			"this release's, the key in another case": "Format_Floor: v0.58\n" + v057Config,
			"this release's, the floor line last":     v057Config + FloorLine + "\n",
		} {
			t.Run(r.name+" reads "+name, func(t *testing.T) {
				assert.NoError(t, r.read(t, file(t, text)))
			})
		}
		for name, text := range map[string]string{
			"a null floor":                  "format_floor:\n" + v057Config,
			"a floor that is a list":        "format_floor: [v0.58]\n" + v057Config,
			"the floor nested in a section": "aws:\n  format_floor: v0.58\n  region: eu-west-1\n",
		} {
			t.Run(r.name+" refuses "+name, func(t *testing.T) {
				assert.ErrorIs(t, r.read(t, file(t, text)), floor.ErrBelow)
			})
		}
	}

	for _, w := range writers {
		t.Run(w.name+" leaves v0.57.0's config as it was", func(t *testing.T) {
			path := file(t, v057Config)
			err := w.write(t, path)
			require.ErrorIs(t, err, floor.ErrBelow)
			assert.Equal(t, refusal(path)+" (left unchanged)", err.Error())
			got, rerr := os.ReadFile(path) // #nosec G304 -- the test's own file
			require.NoError(t, rerr)
			assert.Equal(t, v057Config, string(got), "the file is left byte for byte as it was")
			_, serr := os.Stat(path + ".bak")
			assert.ErrorIs(t, serr, os.ErrNotExist, "nothing is written")
		})
		t.Run(w.name+" writes the floor into a file of only comments", func(t *testing.T) {
			path := file(t, "# mine\n")
			require.NoError(t, w.write(t, path))
			got, err := os.ReadFile(path) // #nosec G304 -- the test's own file
			require.NoError(t, err)
			assert.True(t, strings.HasPrefix(string(got), "# mine\n"), "the comments are kept: %q", got)
			assert.Equal(t, FloorLine, firstSetting(string(got)), "the floor is the first key: %q", got)
			readsBack(t, w.name, w.unread, path)
		})
		t.Run(w.name+" keeps the floor of this release's file, once", func(t *testing.T) {
			path := file(t, "aws:\n  region: eu-west-1\n"+FloorLine+"\n")
			require.NoError(t, w.write(t, path))
			got, err := os.ReadFile(path) // #nosec G304 -- the test's own file
			require.NoError(t, err)
			assert.Equal(t, 1, strings.Count(string(got), floor.Key), "%q", got)
			readsBack(t, w.name, w.unread, path)
		})
	}

	t.Run("a new file WriteConfigKeys writes starts with the floor, and reads back", func(t *testing.T) {
		home, _ := isolate(t)
		t.Cleanup(UnpinConfigFile)
		path := filepath.Join(home, ".cargoship.yaml")
		_, err := WriteNewConfigKeys(path, keys, "# written by setup")
		require.NoError(t, err)
		got, err := os.ReadFile(path) // #nosec G304 -- the test's own file
		require.NoError(t, err)
		assert.True(t, strings.HasPrefix(string(got), "# written by setup\n"), "%q", got)
		assert.Equal(t, FloorLine, firstSetting(string(got)), "the floor is the first key: %q", got)
		s, err := ReadFileSettings(path)
		require.NoError(t, err)
		assert.Equal(t, "work", s.Profile, "the floor is a key the commands read, so the file isn't refused")
		require.NoError(t, CheckConfigFile(path))
		require.NoError(t, NewManager().LoadConfig(path))
	})

	t.Run("the example config is this release's", func(t *testing.T) {
		path := file(t, GenerateExampleConfig())
		_, err := ReadFileSettings(path)
		require.NoError(t, err)
		require.NoError(t, CheckConfigFile(path))
	})
	assert.True(t, errors.Is(floor.Refusal("x"), floor.ErrBelow))
}

// firstSetting is the first line of text that isn't blank or a comment.
func firstSetting(text string) string {
	for _, line := range strings.Split(text, "\n") {
		if l := strings.TrimSpace(line); l != "" && !strings.HasPrefix(l, "#") {
			return line
		}
	}
	return ""
}
