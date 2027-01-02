#!/usr/bin/env bash
# Fail if a test package doesn't isolate itself (#1048, #3235), or test code
# can lift Isolate's network block (#3235).
#
# Why this exists: `go test ./...` used to write ~/.cargoship.yaml,
# ~/.cargoship-context and ~/.cargoship/state on the machine running it — a
# developer's real config, budgets included, could be overwritten by the test
# suite (the #891 data-loss class, reached through tests). internal/testenv
# isolates HOME, the XDG dirs and the AWS config and, without a real-AWS
# opt-in, blocks every request to a host outside loopback (#3235).
#
# Every test package of every module in the repository (each go.mod) calls it,
# from an init in a _test.go file, or from a TestMain:
#
#     func init() { testenv.Isolate() }
#
# It used to be required only of packages that linked home-reading code, so 37
# of the root module's test packages ran without the network block, some of
# them with AWS clients (#3249 review). Now no package is left to judgement.
# The file that calls it must build whenever any of the package's test files
# does: it has no build constraint and no GOOS/GOARCH file-name suffix, or it
# has the one build constraint every test file of the package has.
#
# Isolate's network block is a set of proxy variables, so it holds for code
# that honours them, and for children whose environment test code builds the
# ways the source guard below (TestChildEnvsComeFromTheEnvironment) allows.
# The block has NO exemption (#3249 round 3): no child of a test gets the
# proxy variables the test binary was started with. go runs in it
# (testenv.RunGo, GOPROXY=off), and what needs the network is fetched before
# the tests, outside the test binary: the module cache (go mod download) and
# the compat lane's releases (scripts/ci/compat-fetch.sh).
#
# The guarantee is the OS's, not the guard's. The guard below is a second
# line against ACCIDENTAL forms, not a proof. It reads assignments, the
# in-place changes it lists on a variable or a field of one, and the
# environment arguments of the process starters. It doesn't follow a
# helper's parameters (scrub(cmd.Env)), nested selectors, index expressions
# or pointers (x.cmd.Env, cmds[i].Env, (*p)[0] = …), or writes through a
# shared backing array (append(env[:0], …), sort.Sort(sort.StringSlice(env))),
# or go or gh named by a constant from another file (const goBin = "go").
# scripts/ci/without-network.sh runs a command where no packet leaves the
# machine but to loopback, and first proves it with TestNoNetworkButLoopback:
# a network namespace on Linux, sandbox-exec on macOS. CI's Linux unit and
# integration lanes, their race-detector twins and the macOS smoke lane run
# in it; the compat lane and the real-AWS workflow don't. Locally, the
# pre-commit hook's go test runs in it (on a Linux box that can make no
# namespace, it warns and runs with the block alone), and so should any:
# bash scripts/ci/without-network.sh go test -short ./...
#
# The isolation has two exempt packages, each for its reason; neither is an
# exemption from the network block:
#   internal/testenv: its tests check Isolate itself, each in a fresh child
#     process that a test starts before Isolate has run.
#   examples/library-usage/03-manifest: a standalone example that must not
#     depend on cargoship (CS-15); exempt only while its test links no network
#     or process package. That is checked, below: if it ever links one, the
#     exemption stops holding and this fails.
#
# Usage: scripts/ci/check-test-home-isolation.sh
set -euo pipefail

cd "$(git rev-parse --show-toplevel)"

exempt_testenv=internal/testenv
exempt_example=examples/library-usage/03-manifest

# GOOS and GOARCH names, which make a file-name suffix a build constraint.
known=" $(go tool dist list | tr '/' '\n' | sort -u | tr '\n' ' ') "

# build_line is file's //go:build line, "" when it has none.
build_line() {
  awk '/^\/\/go:build /{print; exit} /^package /{exit}' "$1"
}

# suffixed reports whether file's name ends in a GOOS or GOARCH before
# _test.go, so it builds only there.
suffixed() {
  local base=${1##*/}
  base=${base%_test.go}
  local parts
  IFS=_ read -ra parts <<<"$base"
  local n=${#parts[@]}
  [ "$n" -ge 2 ] && [[ "$known" == *" ${parts[n - 1]} "* ]]
}

missing=()
# Tracked and untracked (not ignored) files, so a new package is checked
# before it is committed. Hidden directories and testdata hold no package.
while IFS= read -r dir; do
  case "$dir" in
    "$exempt_testenv" | "$exempt_example") continue ;;
  esac
  files=("$dir"/*_test.go)
  isolated=
  for f in "${files[@]}"; do
    grep -q 'testenv\.Isolate()' "$f" || continue
    suffixed "$f" && continue
    line=$(build_line "$f")
    if [ -z "$line" ]; then
      isolated=1
      break
    fi
    same=1
    for g in "${files[@]}"; do
      [ "$(build_line "$g")" = "$line" ] || same=
    done
    if [ -n "$same" ]; then
      isolated=1
      break
    fi
  done
  [ -n "$isolated" ] || missing+=("$dir")
done < <(git ls-files -co --exclude-standard -- '*_test.go' | grep -vE '(^|/)(\.[^/]+|testdata|vendor)/' |
  xargs -n1 dirname | sort -u)

if [ ${#missing[@]} -gt 0 ]; then
  echo "check-test-home-isolation: these test packages never isolate themselves, or only under some builds:" >&2
  printf '  %s\n' "${missing[@]}" >&2
  echo "Add a _test.go file, with no build constraint (or the one all the package's test files share), holding:" >&2
  echo "  func init() { testenv.Isolate() }  (internal/testenv, #1048, #3235)" >&2
  exit 1
fi

# The example's exemption holds only while its test binary links no network or
# process package. The testing framework links os/exec itself, so a package the
# framework links is left out; any other that imports one of these fails it.
forbidden=" net net/http os/exec crypto/tls "
baseline=$(cd "$exempt_example" && go list -deps testing testing/internal/testdeps)
linking=()
while IFS='|' read -r ip imports; do
  if grep -qxF "${ip%% *}" <<<"$baseline"; then
    continue
  fi
  for imp in $imports; do
    if [[ "$forbidden" == *" $imp "* ]]; then
      linking+=("$ip imports $imp")
    fi
  done
done < <(cd "$exempt_example" && go list -test -deps -f '{{.ImportPath}}|{{join .Imports " "}}' ./...)
if [ ${#linking[@]} -gt 0 ]; then
  echo "check-test-home-isolation: $exempt_example is exempt from Isolate only while its test links no" >&2
  echo "network or process package, and it now does:" >&2
  printf '  %s\n' "${linking[@]}" >&2
  echo "Keep the example's test to local files, or isolate it (which makes the example depend on cargoship, CS-15)." >&2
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
# its requests reach real AWS. Only internal/testenv names them, and there
# is NO exemption (#3249 round 3): no child of a test gets the variables the
# test binary was started with. The go a test runs gets the block too
# (testenv.RunGo, with GOPROXY=off), what needs the network (the module
# cache, the compat lane's released binaries) is fetched before the tests,
# outside the test binary, and SealedEnv points the variables at a loopback
# trap of the test's own.
#
# Flagged: a line of a _test.go file outside internal/testenv that names one,
# in any case, other than a comment. Naming it is enough: a name held in a
# variable, or an env entry ("HTTPS_PROXY=..."), sets it as surely as a
# Setenv does.
proxy_names=$(
  git grep --untracked -nIiE '(^|[^a-z0-9_])(https?|no)_proxy($|[^a-z0-9_])' -- '*_test.go' ':!internal/testenv/' 2>/dev/null |
    grep -vE '^[^:]+:[0-9]+:[[:space:]]*//' || true
)
if [ -n "$proxy_names" ]; then
  echo "check-test-home-isolation: test code names a proxy variable, which can lift the network block (#3235):" >&2
  sed 's/^/  /' <<<"$proxy_names" >&2
  echo "Leave HTTPS_PROXY, HTTP_PROXY and NO_PROXY, in either case, to testenv.Isolate: no test gets" >&2
  echo "them back. Run go with testenv.RunGo, fetch what needs the network before the tests, point a" >&2
  echo "child at a proxy trap of the test's own with testenv.SealedEnv, and let a test that needs a" >&2
  echo "real host run only under a real-AWS opt-in." >&2
  exit 1
fi

# Every child process that test code starts, in a _test.go file or a
# test-helper package, gets an environment that comes from os.Environ() or a
# testenv helper (#3235): one built from nothing, or filtered by hand, can run
# outside the block, and so can one changed in place. No test calls
# os.Clearenv, runs go but through testenv.RunGo, or runs gh: there is no
# exemption. The Go guard type-checks every module's test code (go/types, on
# go list's export data), which a grep can't read closely enough; its table
# test pins each form it flags. It runs here, without -short: the -short
# lanes skip it.
#
# The guard runs go list as the tests run go (testenv.RunGo, GOPROXY=off), so
# each module's module cache is filled first, here, outside the test binary.
while IFS= read -r mod; do
  go -C "$(dirname "$mod")" mod download
done < <(find . -path './.*' -prune -o -name vendor -prune -o -name go.mod -print | sort)
if ! out=$(go test -count=1 -run '^(TestChildEnvsComeFromTheEnvironment|TestEnvBypasses|TestNeedsTypesSeesAliases)$' ./internal/testenv/ 2>&1); then
  echo "check-test-home-isolation: a child process's environment can run outside the network block (#3235):" >&2
  sed 's/^/  /' <<<"$out" >&2
  exit 1
fi
echo "check-test-home-isolation: OK"
