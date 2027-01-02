#!/usr/bin/env bash
# Fail if a test package can reach the developer's home directory without
# isolating it first (#1048), or a test can lift Isolate's network block
# (#3235).
#
# Why this exists: `go test ./...` used to write ~/.cargoship.yaml,
# ~/.cargoship-context and ~/.cargoship/state on the machine running it — a
# developer's real config, budgets included, could be overwritten by the test
# suite (the #891 data-loss class, reached through tests). internal/testenv
# isolates HOME, the XDG dirs and the AWS config; every test package that links
# home-reading code must call it from an init in a _test.go file:
#
#     func init() { testenv.Isolate() }
#
# "Home-reading code" is found, not listed: any non-test package in this module
# that calls os.UserHomeDir, os.UserConfigDir, os.UserCacheDir or homedir.Dir,
# plus the AWS SDK config loader (it reads ~/.aws and AWS_PROFILE). A test
# package needs isolation when its test binary links one of those packages.
#
# Usage: scripts/ci/check-test-home-isolation.sh
set -euo pipefail

cd "$(git rev-parse --show-toplevel)"
module=$(go list -m)

# Directories of non-test Go files that look up a home/config/cache directory.
home_pkgs=$(
  grep -rlE 'os\.User(Home|Config|Cache)Dir\(|homedir\.Dir\(' --include='*.go' cmd pkg internal 2>/dev/null |
    grep -v '_test\.go$' | grep -v '^internal/testenv/' |
    xargs -n1 dirname | sed "s|^|$module/|"
  # The AWS SDK's config loader reads ~/.aws and AWS_PROFILE: a test binary
  # linking it can reach the developer's real AWS profile.
  echo "github.com/aws/aws-sdk-go-v2/config"
)
home_pkgs=$(sort -u <<<"$home_pkgs")
if [ -z "$home_pkgs" ]; then
  echo "check-test-home-isolation: no home-reading packages found (unexpected)" >&2
  exit 1
fi

missing=()
# One `go list -test` call: for each test binary (ImportPath ending .test), its
# directory and every linked package. Variant suffixes like " [x.test]" are
# stripped so a package's own test variant counts as linking it.
while IFS='|' read -r ip dir deps; do
  [[ "$ip" == *.test ]] || continue
  linked=$(tr ' ' '\n' <<<"$deps" | sed 's/ \[.*\]$//' | sort -u)
  if ! comm -12 <(echo "$home_pkgs") <(echo "$linked") | grep -q .; then
    continue
  fi
  if ! grep -lq 'testenv\.Isolate()' "$dir"/*_test.go 2>/dev/null; then
    missing+=("${dir#"$PWD"/}")
  fi
done < <(go list -test -f '{{.ImportPath}}|{{.Dir}}|{{join .Deps " "}}' ./cmd/... ./pkg/... ./internal/...)

# Suites under tests/ (e2e, integration, benchmarks) run the cargoship BINARY
# with os.Environ(): they link nothing home-reading, yet the child reads the
# real config. They're build-tagged, so `go list` can't see them; require
# isolation in every one by file, whatever its tag.
while IFS= read -r dir; do
  if ! grep -lq 'testenv\.Isolate()' "$dir"/*_test.go 2>/dev/null; then
    missing+=("$dir")
  fi
done < <(find tests -name '*_test.go' -exec dirname {} \; | sort -u)

if [ ${#missing[@]} -gt 0 ]; then
  echo "check-test-home-isolation: these test packages can reach the real HOME but never isolate it:" >&2
  printf '  %s\n' "${missing[@]}" >&2
  echo "Add a _test.go file with:  func init() { testenv.Isolate() }  (internal/testenv, #1048)" >&2
  exit 1
fi

# Test code must not write a repository's git config (#1255). Git exports
# GIT_DIR and its relatives to everything it spawns, and they beat `git -C` and
# cmd.Dir, so a test's `git config user.name …` run from the pre-commit hook
# lands in the developer's real .git/config. A test identity did, and authored
# about 100 commits before anyone noticed. Identity belongs in GIT_AUTHOR_* and
# GIT_COMMITTER_* (see gitEnv in pkg/manifest/git_test.go).
#
# Flagged: a `git config` call in a test file (Go, Python or shell), written as
# git's own arguments ("git", …, "config"), a git helper's (mustGit(t, dir,
# "config", …)) or a shell command (git config …). Allowed: --file/-f (an
# explicit config file), a read (--get*, --list/-l), comments, and a line that
# says why it is safe with "git-config-ok: <reason>" (a temp GIT_DIR, say).
git_config_calls=$(
  git grep -nE \
    -e '[Gg]it[A-Za-z0-9_]*\([^)]*"config"' \
    -e "[\"']git[\"'],.*[\"']config[\"']" \
    -e '(^|[^A-Za-z0-9_.-])git[[:space:]]+(-C[[:space:]]+[^[:space:]]+[[:space:]]+)?config([[:space:]]|$|")' \
    -- '*_test.go' 'tests/**/*.sh' 'tests/**/*.py' 'dvc-cargoship/tests/*.py' 2>/dev/null |
    grep -vE '^[^:]+:[0-9]+:[[:space:]]*(//|#)' |
    grep -vE -e '--file|"-f"|'"'-f'"'|[[:space:]]-f[[:space:]]' \
      -e '--get|--list|"-l"|[[:space:]]-l([[:space:]]|$)' \
      -e 'git-config-ok:' || true
)
if [ -n "$git_config_calls" ]; then
  echo "check-test-home-isolation: test code runs 'git config' that can write a repository's config (#1255):" >&2
  sed 's/^/  /' <<<"$git_config_calls" >&2
  echo "Set the identity with GIT_AUTHOR_*/GIT_COMMITTER_* instead, or pass --file; if the call is safe" >&2
  echo "(a temp GIT_DIR), add a 'git-config-ok: <reason>' comment on that line." >&2
  exit 1
fi

# No test may lift the network block (#3235). Without a real-AWS opt-in,
# testenv.Isolate points HTTPS_PROXY and HTTP_PROXY at a dead loopback port
# and NO_PROXY at loopback alone, so no request the test binary, or a process
# it starts, sends to a host outside loopback leaves the machine. A test that
# set, unset or cleared one, for itself or in a child's environment, would let
# its requests reach real AWS. Only internal/testenv names them: GoToolEnv, the
# one exemption, drops them for the go tool, and ProxyTrapEnv points them at a
# loopback trap of the test's own.
#
# Flagged: a line of a _test.go file outside internal/testenv that names one,
# in any case, other than a comment. Naming it is enough: a name held in a
# variable, or an env entry ("HTTPS_PROXY=..."), sets it as surely as a
# Setenv does.
proxy_names=$(
  git grep -nIiE '(^|[^a-z0-9_])(https?|no)_proxy($|[^a-z0-9_])' -- '*_test.go' ':!internal/testenv/' 2>/dev/null |
    grep -vE '^[^:]+:[0-9]+:[[:space:]]*//' || true
)
if [ -n "$proxy_names" ]; then
  echo "check-test-home-isolation: test code names a proxy variable, which can lift the network block (#3235):" >&2
  sed 's/^/  /' <<<"$proxy_names" >&2
  echo "Leave HTTPS_PROXY, HTTP_PROXY and NO_PROXY to testenv.Isolate. Run the go tool with" >&2
  echo "testenv.GoToolEnv(), point a child at a proxy trap of the test's own with testenv.ProxyTrapEnv," >&2
  echo "and let a test that needs a real host run only under a real-AWS opt-in." >&2
  exit 1
fi
echo "check-test-home-isolation: OK"
