package config

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestSearchDirs_HonoursXDGConfigHome pins #2709: the user config directory
// is $XDG_CONFIG_HOME/cargoship when XDG_CONFIG_HOME is an absolute path,
// and ~/.config/cargoship when it is unset or relative, which the XDG Base
// Directory spec has ignored. ~/.config/cargoship was searched whatever it
// said.
func TestSearchDirs_HonoursXDGConfigHome(t *testing.T) {
	home, _ := isolate(t)
	xdg := t.TempDir()
	for _, tc := range []struct {
		name, xdg, want string
	}{
		{name: "unset", want: filepath.Join(home, ".config", "cargoship")},
		{name: "absolute", xdg: xdg, want: filepath.Join(xdg, "cargoship")},
		{name: "relative", xdg: "config", want: filepath.Join(home, ".config", "cargoship")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("XDG_CONFIG_HOME", tc.xdg)
			assert.Equal(t, []string{home, tc.want, "."}, SearchDirs())
		})
	}

	t.Setenv("XDG_CONFIG_HOME", xdg)
	in := filepath.Join(xdg, "cargoship", ".cargoship.yaml")
	touch(t, in)
	touch(t, filepath.Join(home, ".config", "cargoship", ".cargoship.yaml"))
	p, w, err := ResolveConfigFile("")
	assert.NoError(t, err)
	assert.Equal(t, in, p, "the file in XDG_CONFIG_HOME, not ~/.config")
	assert.Empty(t, w)
	got, err := WriteTarget("")
	assert.NoError(t, err)
	assert.Equal(t, in, got, "setup and config --edit write the file in use")
}
