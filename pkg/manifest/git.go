package manifest

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// gitTimeout is the maximum wall-clock time allowed for all git commands
// issued during a single ExtractGitMetadata call.
const gitTimeout = 15 * time.Second

// ErrNotGitWorkTree is ExtractGitMetadata's error for a path in no git work
// tree: outside every repository, or in a bare one or a .git directory.
var ErrNotGitWorkTree = errors.New("not in a git work tree")

// ErrNoGitCommit is ExtractGitMetadata's error for a work tree whose HEAD
// names no commit yet, as a new repository's.
var ErrNoGitCommit = errors.New("the git repository has no commit")

// maxGitMessage caps the bytes of git's own message an error repeats.
const maxGitMessage = 400

// ExtractGitMetadata returns Git repository state for the repository that
// contains repoPath.
//
// It returns an error, and no metadata, when the state can't be read
// (#2317 review): ErrNotGitWorkTree for a path in no work tree,
// ErrNoGitCommit for a repository with no commit, and any other failure with
// git's message, as for a path that doesn't exist, no git on PATH, git's
// "detected dubious ownership", or the gitTimeout. Before, each of these was
// a zero-value GitMetadata and a nil error, which a caller couldn't tell
// from "not a repository".
//
// Individual fields are left empty when the corresponding git command fails
// for a legitimate reason:
//   - Branch is empty when HEAD is in detached state
//   - Tag is empty when no annotated or lightweight tag points exactly at HEAD
//   - Remote is empty when no remote named "origin" is configured, or when its
//     URL holds credentials that can't be separated from it (see redactRemoteURL)
//
// The repoPath argument is sanitized with filepath.Clean + filepath.Abs before
// being passed to git, preventing path-traversal sequences from reaching the
// subprocess (git -C <path> …).
func ExtractGitMetadata(repoPath string) (*GitMetadata, error) {
	// Sanitize: normalise and resolve to an absolute path.
	absPath, err := filepath.Abs(filepath.Clean(repoPath))
	if err != nil {
		return nil, fmt.Errorf("resolve %s: %w", repoPath, err)
	}
	if _, err := os.Stat(absPath); err != nil {
		return nil, err
	}
	if _, err := exec.LookPath("git"); err != nil {
		return nil, fmt.Errorf("git isn't installed: %w", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), gitTimeout)
	defer cancel()

	// "false" inside a .git directory or a bare repository, and a failure
	// that says so outside every repository. Any other failure, as git's
	// refusal of a repository another user owns, is git's error.
	inside, err := gitRun(ctx, absPath, "rev-parse", "--is-inside-work-tree")
	switch {
	case err != nil && strings.Contains(err.Error(), "not a git repository"):
		return nil, fmt.Errorf("%w: %w", ErrNotGitWorkTree, err)
	case err != nil:
		return nil, gitTimedOut(ctx, err)
	case inside != "true":
		return nil, ErrNotGitWorkTree
	}

	meta := &GitMetadata{}

	// HEAD commit SHA (full 40-character hex). --verify --quiet exits 1, and
	// says nothing, when HEAD names no commit.
	commit, err := gitRun(ctx, absPath, "rev-parse", "--verify", "--quiet", "HEAD^{commit}")
	var exit *exec.ExitError
	switch {
	case errors.As(err, &exit) && exit.ExitCode() == 1 && ctx.Err() == nil:
		return nil, ErrNoGitCommit
	case err != nil:
		return nil, gitTimedOut(ctx, err)
	}
	meta.Commit = commit

	// Current branch name; fails (exit 128) in detached-HEAD state — leave empty.
	if branch, err := gitRun(ctx, absPath, "symbolic-ref", "--short", "HEAD"); err == nil {
		meta.Branch = branch
	}

	// Exact tag at HEAD; fails when HEAD has no tag — leave empty.
	if tag, err := gitRun(ctx, absPath, "describe", "--tags", "--exact-match", "HEAD"); err == nil {
		meta.Tag = tag
	}

	// Fetch URL of the "origin" remote; fails when no origin is configured.
	// #1042: without any credentials in it.
	if remote, err := gitRun(ctx, absPath, "remote", "get-url", "origin"); err == nil {
		meta.Remote = redactRemoteURL(remote)
	}

	// Dirty working tree: any output from git status --porcelain means
	// changes. In a work tree it has no reason to fail, and a failure left a
	// tree with changes recorded as clean.
	status, err := gitRun(ctx, absPath, "status", "--porcelain")
	if err != nil {
		return nil, gitTimedOut(ctx, err)
	}
	meta.Dirty = status != ""

	// A command the timeout ended reads as one that failed for a legitimate
	// reason, as a branch-less HEAD: a field left empty that shouldn't be.
	if ctx.Err() != nil {
		return nil, gitTimedOut(ctx, ctx.Err())
	}
	return meta, nil
}

// gitTimedOut is err, said as git running past gitTimeout when ctx's deadline
// passed.
func gitTimedOut(ctx context.Context, err error) error {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return fmt.Errorf("git didn't finish within %v: %w", gitTimeout, err)
	}
	return err
}

// redactRemoteURL removes credentials from a git remote URL before it is
// stored in the manifest (#1042). CI commonly clones from
// https://<token>@host/… or https://user:<token>@host/…, and the manifest is
// usually plaintext in S3.
//
// An ssh login name with no password (ssh://git@host/…) is no secret and is
// kept. scp-style remotes (git@host:path) and local paths carry no password or
// token and are returned as given. A URL that holds an '@' but can't be parsed
// is dropped: its credentials can't be told apart from the rest, and an absent
// remote is better than a leaked token.
func redactRemoteURL(raw string) string {
	if !strings.Contains(raw, "://") {
		return raw
	}
	u, err := url.Parse(raw)
	if err != nil {
		if strings.Contains(raw, "@") {
			return ""
		}
		return raw
	}
	if u.User == nil {
		return raw
	}
	if _, hasPassword := u.User.Password(); !hasPassword && isSSHScheme(u.Scheme) {
		return raw
	}
	u.User = nil
	return u.String()
}

// isSSHScheme reports whether a remote URL scheme is git over ssh.
func isSSHScheme(scheme string) bool {
	switch strings.ToLower(scheme) {
	case "ssh", "git+ssh", "ssh+git":
		return true
	}
	return false
}

// gitRun executes `git -C dir <args…>` with the given context and returns the
// trimmed stdout. A failure's error is git's exit status with its message,
// sanitized (gitMessage), wrapping the *exec.ExitError. git runs in the C
// locale, so its messages aren't translated: ExtractGitMetadata matches one.
func gitRun(ctx context.Context, dir string, args ...string) (string, error) {
	cmdArgs := make([]string, 0, 2+len(args))
	cmdArgs = append(cmdArgs, "-C", dir)
	cmdArgs = append(cmdArgs, args...)

	cmd := exec.CommandContext(ctx, "git", cmdArgs...)
	cmd.Env = append(gitCleanEnv(), "LC_ALL=C")
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		if msg := gitMessage(stderr.String()); msg != "" {
			return "", fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, msg)
		}
		return "", fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
	}
	return strings.TrimSpace(stdout.String()), nil
}

// gitMessage is git's stderr made fit to repeat in an error: each run of
// space, newline or control character one space, and at most maxGitMessage
// bytes. Git puts paths and remote names in its messages, but no credential
// (a remote URL's is redacted before it is stored, redactRemoteURL).
func gitMessage(stderr string) string {
	var b strings.Builder
	space := false
	for _, r := range stderr {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			space = b.Len() > 0
			continue
		}
		if space {
			b.WriteByte(' ')
			space = false
		}
		b.WriteRune(r)
	}
	msg := b.String()
	if len(msg) > maxGitMessage {
		cut := maxGitMessage
		for cut > 0 && !utf8.RuneStart(msg[cut]) {
			cut--
		}
		msg = msg[:cut] + "…"
	}
	return msg
}

// gitEnvOverrides are the environment variables that make git ignore `-C dir`
// and operate on a different repository. Git exports them to every process it
// spawns, so any tool invoked from a hook or an alias inherits them.
var gitEnvOverrides = []string{
	"GIT_DIR",
	"GIT_WORK_TREE",
	"GIT_INDEX_FILE",
	"GIT_OBJECT_DIRECTORY",
	"GIT_ALTERNATE_OBJECT_DIRECTORIES",
	"GIT_COMMON_DIR",
	"GIT_PREFIX",
	"GIT_CEILING_DIRECTORIES",
}

// gitCleanEnv returns the current environment with git's repository-location
// overrides removed, so `-C dir` alone decides which repository is inspected.
//
// Without this, GIT_DIR wins over -C: running CargoShip from a git hook, an
// alias, or `git bisect run` would attribute the manifest's provenance to
// whatever repository git had exported rather than the directory being
// archived — recording a commit and branch that never contained the data. The
// manifest is a trust artifact, so a plausible-but-wrong value is worse than
// an absent one.
func gitCleanEnv() []string {
	env := os.Environ()
	out := make([]string, 0, len(env))
	for _, kv := range env {
		key := kv
		if i := strings.IndexByte(kv, '='); i >= 0 {
			key = kv[:i]
		}
		if slices.Contains(gitEnvOverrides, key) {
			continue
		}
		out = append(out, kv)
	}
	return out
}
