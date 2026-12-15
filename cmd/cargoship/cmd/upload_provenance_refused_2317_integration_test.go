//go:build integration

package cmd

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// uploadSplit is upload with stdout and stderr apart, for a test of what
// each carries.
func (e *uploadEmulator) uploadSplit(t *testing.T, src, prefix string, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	var out, errOut bytes.Buffer
	c := NewUploadCmd()
	c.SetArgs(append([]string{src, "s3://" + e.bucket + "/" + prefix,
		"--region", testRegion, "--quiet", "--ignore-budget"}, args...))
	c.SetOut(&out)
	c.SetErr(&errOut)
	c.SilenceUsage = true
	err = c.Execute()
	return out.String(), errOut.String(), err
}

// gitIn runs git args in dir, in an environment that no git hook's GIT_DIR
// can redirect to another repository, with no user or system config.
func gitIn(t *testing.T, dir string, args ...string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("needs git")
	}
	var env []string
	for _, kv := range os.Environ() {
		if k, _, _ := strings.Cut(kv, "="); !strings.HasPrefix(k, "GIT_") {
			env = append(env, kv)
		}
	}
	c := exec.Command("git", args...)
	c.Dir = dir
	c.Env = append(env, "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_SYSTEM="+os.DevNull,
		"GIT_AUTHOR_NAME=CargoShip Test", "GIT_AUTHOR_EMAIL=test@cargoship.test",
		"GIT_COMMITTER_NAME=CargoShip Test", "GIT_COMMITTER_EMAIL=test@cargoship.test")
	out, err := c.CombinedOutput()
	require.NoError(t, err, "git %v: %s", args, out)
}

// outsideAnyWorkTree is smallTree's source, after a check that no git work
// tree holds it, as one would if the temporary directory were inside a
// checkout. The extraction drops GIT_DIR, GIT_CEILING_DIRECTORIES and the
// other variables that move git to another repository (gitCleanEnv), so none
// is set for the test either.
func outsideAnyWorkTree(t *testing.T) string {
	t.Helper()
	src := smallTree(t)
	for _, kv := range os.Environ() {
		if k, _, _ := strings.Cut(kv, "="); strings.HasPrefix(k, "GIT_") {
			t.Setenv(k, "")
			require.NoError(t, os.Unsetenv(k))
		}
	}
	if git, err := exec.LookPath("git"); err == nil {
		if out, err := exec.Command(git, "-C", src, "rev-parse", "--show-toplevel").Output(); err == nil {
			t.Skipf("the temporary directory is in the git work tree %s", strings.TrimSpace(string(out)))
		}
	}
	return src
}

// fakeGit puts first on PATH a git that prints msg on stderr and exits with
// code, whatever it is asked, as a git that refuses the repository does.
func fakeGit(t *testing.T, msg string, code int) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the fake git is a shell script")
	}
	dir := t.TempDir()
	script := fmt.Sprintf("#!/bin/sh\nprintf '%%s\\n' %q >&2\nexit %d\n", msg, code)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "git"), []byte(script), 0o700))
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// TestUpload_AFailedProvenanceExtractionIsRefused pins #2317. `upload
// --git-metadata` of a source outside a git repository, and `--dvc-stage`
// with a dvc.yaml or dvc.lock that can't be parsed, only warned: the upload
// stored everything with no git or DVC metadata in its manifest, though it was
// asked for, and exited 0, with "error": null under --json. Each is refused
// now, before anything is stored: exit 2 where the flag can't apply to the
// source, as for a --dvc-stage that names no stage (#1461), and exit 1 where
// the metadata can't be read. Under --json, stdout is the error object alone.
func TestUpload_AFailedProvenanceExtractionIsRefused(t *testing.T) {
	e := newUploadEmulator(t)
	dvcTree := func(files map[string]string) func(*testing.T) string {
		return func(t *testing.T) string {
			files["a.txt"] = "cargoship-test provenance a\n"
			return writeSourceTree(t, files)
		}
	}
	for i, tc := range []struct {
		name string
		src  func(*testing.T) string
		args []string
		exit int
		says string
	}{
		{"--git-metadata outside a git repository", outsideAnyWorkTree, []string{"--git-metadata"}, ExitUsage,
			"is not in a git repository with a commit"},
		{"--git-metadata in a repository with no commit", func(t *testing.T) string {
			src := smallTree(t)
			gitIn(t, src, "init", "-q")
			return src
		}, []string{"--git-metadata"}, ExitUsage, "is not in a git repository with a commit"},
		{"--git-metadata with no git installed", func(t *testing.T) string {
			src := smallTree(t)
			t.Setenv("PATH", t.TempDir()) // no git on it
			return src
		}, []string{"--git-metadata"}, ExitError, "git isn't installed"},
		// #2317 review: a git that fails for another reason exits 1 with its
		// message. It exited 2, "not in a git repository", for all of them.
		{"--git-metadata with a git that refuses the repository", func(t *testing.T) string {
			src := smallTree(t)
			fakeGit(t, "fatal: detected dubious ownership in repository at '"+src+"'", 128)
			return src
		}, []string{"--git-metadata"}, ExitError, "detected dubious ownership in repository at"},
		{"--dvc-stage with a dvc.yaml that can't be parsed", dvcTree(map[string]string{"dvc.yaml": "stages: [\n"}),
			[]string{"--dvc-stage", "train"}, ExitError, "parse dvc.yaml"},
		{"--dvc-stage with a dvc.lock that can't be parsed", dvcTree(map[string]string{
			"dvc.yaml": "stages:\n  train:\n    cmd: python train.py\n",
			"dvc.lock": "stages: [\n",
		}), []string{"--dvc-stage", "train"}, ExitError, "parse dvc.lock"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prefix := fmt.Sprintf("provenance-2317-%d", i)
			stdout, stderr, err := e.uploadSplit(t, tc.src(t), prefix, append(tc.args, "--json")...)
			require.Error(t, err, "the upload must be refused\nstdout: %s\nstderr: %s", stdout, stderr)
			assert.Equal(t, tc.exit, ExitCode(err), "%v", err)
			assert.Contains(t, err.Error(), tc.says)
			assert.Contains(t, err.Error(), "Nothing was uploaded")
			assert.Empty(t, e.keys(t, prefix), "nothing may be uploaded")
			var res uploadErrorResult
			require.NoError(t, json.Unmarshal([]byte(stdout), &res), "stdout is the JSON result alone: %s", stdout)
			assert.Contains(t, res.Error, tc.says, "the JSON result names the failure")
			assert.Equal(t, tc.exit, res.ExitCode)
		})
	}

	t.Run("a repository with a commit is recorded", func(t *testing.T) {
		src := smallTree(t)
		gitIn(t, src, "init", "-q")
		gitIn(t, src, "commit", "-q", "--allow-empty", "-m", "cargoship-test 2317")
		_, err := e.upload(t, src, "provenance-2317-ok", "--git-metadata")
		require.NoError(t, err)
		ms := e.manifestsUnder(t, "provenance-2317-ok")
		require.Len(t, ms, 1)
		require.NotNil(t, ms[0].GitMetadata)
		assert.Len(t, ms[0].GitMetadata.Commit, 40)
	})
}
