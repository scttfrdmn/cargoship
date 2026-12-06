package cmd

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoshipconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/launch"
)

// TestWatchRoot_DotDotAfterALink pins #1614 item 1. A watch path such as
// /x/link/../secret was checked for links as text, cleaned to /x/secret, so
// no link was found, while the scan walked the path as written, where the OS
// resolves link/.. from the link's target. The agent backed up a directory
// the path doesn't name, without follow_root_symlink and without a pin. The
// path's components are now checked as written.
func TestWatchRoot_DotDotAfterALink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation requires privilege on Windows")
	}
	base, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	inner, secret := filepath.Join(base, "real", "inner"), filepath.Join(base, "real", "secret")
	require.NoError(t, os.MkdirAll(inner, 0o750))
	require.NoError(t, os.MkdirAll(secret, 0o750))
	link := filepath.Join(base, "link")
	require.NoError(t, os.Symlink(inner, link))
	path := link + string(filepath.Separator) + ".." + string(filepath.Separator) + "secret" // base/link/../secret

	_, _, err = watchRoot(path, false, "", pullRootLinkHints)
	if err == nil || !strings.Contains(err.Error(), "through the symbolic link "+link) {
		t.Errorf("watchRoot(%s) without follow_root_symlink = %v, want a refusal naming the link %s", path, err, link)
	}
	dir, pin, err := watchRoot(path, true, "", pullRootLinkHints)
	require.NoError(t, err)
	assert.Equal(t, secret, dir, "a followed path is the directory the OS resolves it to")
	assert.True(t, pin, "a followed path is pinned")
}

// TestValidateGhostshipConfig_WatchPathMustBeAbsoluteAndClean pins #1614
// item 1's hardening: validate-config and sign-config refuse a watch path
// that isn't absolute, or isn't clean, before it is deployed. A relative path
// depends on the agent's working directory, and a "." or ".." segment, a
// doubled separator or a trailing one names the directory differently from
// how the agent pins and compares it.
func TestValidateGhostshipConfig_WatchPathMustBeAbsoluteAndClean(t *testing.T) {
	for _, tc := range []struct {
		path string
		want string // "" = accepted
	}{
		{"/data", ""},
		{"/srv/nas/docs", ""},
		{"/", ""},
		{`C:\data`, ""},
		{`C:\data\docs`, ""},
		{`\\nas\share\docs`, ""},
		{"data", "isn't absolute"},
		{"./data", "isn't absolute"},
		{`data\docs`, "isn't absolute"},
		{"/x/link/../secret", `has a "." or ".." segment`},
		{"/data/./docs", `has a "." or ".." segment`},
		{"/data/..", `has a "." or ".." segment`},
		{`C:\data\..\secret`, `has a "." or ".." segment`},
		{"/data/", "has an empty segment"},
		{"/data//docs", "has an empty segment"},
	} {
		cfg := &launch.GhostShipConfig{ID: "w1", S3Config: cargoshipconfig.S3Config{Bucket: "b"},
			WatchPaths: []launch.WatchPath{{Path: tc.path}}}
		var got []string
		for _, is := range validateGhostshipConfig(cfg) {
			if is.Field == "watch_paths[0].path" && is.Severity == launch.SeverityError {
				got = append(got, is.Message)
			}
		}
		switch {
		case tc.want == "" && len(got) > 0:
			t.Errorf("watch path %q was refused: %v", tc.path, got)
		case tc.want != "" && (len(got) == 0 || !strings.Contains(got[0], tc.want)):
			t.Errorf("watch path %q: errors %v, want one saying it %s", tc.path, got, tc.want)
		}
	}
}
