package manifest

import (
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestExtractGitMetadata_RemoteCredentialsNotStored pins #1042. --git-metadata
// stored `git remote get-url origin` verbatim, and CI commonly clones from a
// URL with a token in it, so the token landed in a manifest that is usually
// plaintext in S3.
func TestExtractGitMetadata_RemoteCredentialsNotStored(t *testing.T) {
	skipIfNoGit(t)
	// No url.<base>.insteadOf from the machine's config may rewrite the remote.
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_SYSTEM", os.DevNull)

	for _, tc := range []struct{ name, remote, want string }{
		{"token as user", "https://ghp_cargoshipTestToken@github.com/o/r.git", "https://github.com/o/r.git"},
		{"user and token", "https://x-access-token:cargoshipTestToken@github.com/o/r.git", "https://github.com/o/r.git"},
		{"with a port", "https://oauth2:cargoshipTestToken@gitlab.example.com:8443/g/r.git", "https://gitlab.example.com:8443/g/r.git"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			initRepo(t, dir)
			mustGit(t, dir, "remote", "add", "origin", tc.remote)

			meta, err := ExtractGitMetadata(dir)
			require.NoError(t, err)
			assert.NotContains(t, meta.Remote, "cargoshipTestToken", "the token must not reach the manifest")
			assert.Equal(t, tc.want, meta.Remote)
		})
	}
}

func TestRedactRemoteURL(t *testing.T) {
	for _, tc := range []struct{ name, in, want string }{
		{"token as user", "https://tok@github.com/o/r.git", "https://github.com/o/r.git"},
		{"user and password", "https://u:p%40ss@host.example/r.git", "https://host.example/r.git"},
		{"http", "http://tok@host.example/r", "http://host.example/r"},
		{"empty userinfo", "https://@host.example/r", "https://host.example/r"},
		{"no credentials", "https://github.com/o/r.git", "https://github.com/o/r.git"},
		{"ssh login name is kept", "ssh://git@github.com/o/r.git", "ssh://git@github.com/o/r.git"},
		{"git+ssh login name is kept", "git+ssh://git@host.example/r", "git+ssh://git@host.example/r"},
		{"ssh password is dropped", "ssh://git:secret@host.example/r", "ssh://host.example/r"},
		{"scp-style has no secret", "git@github.com:o/r.git", "git@github.com:o/r.git"},
		{"local path", "/srv/git/r.git", "/srv/git/r.git"},
		{"windows path", `C:\repos\r.git`, `C:\repos\r.git`},
		{"file URL", "file:///srv/git/r.git", "file:///srv/git/r.git"},
		{"@ in the path is not userinfo", "https://host.example/org/r@v1", "https://host.example/org/r@v1"},
		{"unparseable with credentials is dropped", "https://u:pa#ss@host.example/r", ""},
		{"slash in an unescaped password is dropped", "https://u:pa/ss@host.example/r", ""},
		{"unparseable without credentials is kept", "https://host.example:port/r", "https://host.example:port/r"},
		{"empty", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, redactRemoteURL(tc.in))
		})
	}
}
