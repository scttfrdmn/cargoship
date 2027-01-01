#!/usr/bin/env bash
# scripts/ci/test-docs-release-refs.sh
#
# Tests scripts/ci/docs-release-refs.sh, which picks a Deploy Documentation
# run's root tree and decides whether the run deploys (#898, #3119). A wrong
# root, or a wrong "deploy", serves the wrong release's docs for that commit
# until another commit deploys, and nothing on a run's page shows it. So each
# case checks latest_ref, release_pending and the exit code, against the tags
# of a throwaway git repository.
#
# Exit codes: 0 = every case passed; 1 = a case failed.

set -euo pipefail

here=$(cd "$(dirname "$0")" && pwd)
script="$here/docs-release-refs.sh"
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
failed=0

# A hook or a caller can export GIT_DIR and friends, which would point the
# throwaway repository's commands at the real one; and global config (signing,
# hooks) has no business here.
unset GIT_DIR GIT_WORK_TREE GIT_INDEX_FILE GIT_PREFIX GIT_COMMON_DIR \
  GIT_OBJECT_DIRECTORY GIT_ALTERNATE_OBJECT_DIRECTORIES
export GIT_CONFIG_GLOBAL=/dev/null GIT_CONFIG_NOSYSTEM=1

# The repository: v0.1.0 predates the docs site; every later tag has it.
# v0.58.0-rc.1 is a published prerelease, v0.59.0 a draft (a tag the release
# listing leaves out), v0.60.0 a stable release whose tree has no site.
repo="$work/repo"
mkdir -p "$repo"
(
  cd "$repo"
  git init -q
  git config user.email ci@example.invalid
  git config user.name ci
  git config commit.gpgsign false
  git config tag.gpgsign false
  echo one >README
  git add README
  git commit -qm one
  git tag v0.1.0
  mkdir -p docs/.vitepress
  echo 'export default {}' >docs/.vitepress/config.mts
  git add docs
  git commit -qm site
  git tag v0.56.1
  git tag v0.57.0
  git tag v0.58.0-rc.1
  git tag v0.58.0
  git tag v0.59.0
  git rm -q docs/.vitepress/config.mts
  git commit -qm 'no site'
  git tag v0.60.0
)

# list NAME LINE...: write a release listing and print its path.
list() {
  local name=$1
  shift
  printf '%s\n' "$@" >"$work/$name"
  echo "$work/$name"
}

# check NAME EVENT REF_TYPE REF_NAME VERSION RELEASES_FILE WANT_EXIT WANT_LATEST WANT_PENDING
# WANT_LATEST and WANT_PENDING are "-" for a case that must write nothing.
check() {
  local name=$1 event=$2 ref_type=$3 ref_name=$4 version=$5 releases=$6
  local want_exit=$7 want_latest=$8 want_pending=$9 out got_exit got_latest got_pending
  out="$work/output"
  : >"$out"
  got_exit=0
  (cd "$repo" && GITHUB_OUTPUT="$out" GITHUB_EVENT_NAME="$event" GITHUB_REF_TYPE="$ref_type" \
    GITHUB_REF_NAME="$ref_name" bash "$script" "$releases" "$version") >"$work/stdout" 2>&1 || got_exit=$?
  got_latest=$(sed -n 's/^latest_ref=//p' "$out")
  got_pending=$(sed -n 's/^release_pending=//p' "$out")
  [ -n "$got_latest" ] || got_latest="-"
  [ -n "$got_pending" ] || got_pending="-"
  if [ "$got_exit" -ne "$want_exit" ] || [ "$got_latest" != "$want_latest" ] || [ "$got_pending" != "$want_pending" ]; then
    echo "FAIL: ${name}: exit ${got_exit} (want ${want_exit}), latest_ref=${got_latest} (want ${want_latest}), release_pending=${got_pending} (want ${want_pending})"
    sed 's/^/    /' "$work/stdout"
    failed=1
    return
  fi
  if [ "$got_pending" = true ] && ! grep -q '^::notice::Release ' "$work/stdout"; then
    echo "FAIL: ${name}: held the deploy without a notice saying why"
    failed=1
    return
  fi
  echo "ok: ${name}"
}

# v0.57.0 is the newest stable release; v0.58.0-rc.1 is a published prerelease.
std=$(list std "v0.58.0-rc.1 true" "v0.57.0 false" "v0.56.1 false" "v0.1.0 false")
# name                                          event              type   ref_name      version       file  exit latest   pending
check "main push, release published"            push               branch main          0.57.0        "$std" 0   v0.57.0  false
check "main push, release not published"        push               branch main          0.59.0        "$std" 0   v0.57.0  true
check "main push, no version"                   push               branch main          ""            "$std" 0   v0.57.0  false
check "main push, version is a prefix of one"   push               branch main          0.57          "$std" 0   v0.57.0  true
check "main push, version not a whole tag"      push               branch main          0.5           "$std" 0   v0.57.0  true
check "tag push, release published"             push               tag    v0.57.0       0.57.0        "$std" 0   v0.57.0  false
check "tag push, release not published"         push               tag    v0.59.0       0.59.0        "$std" 0   v0.57.0  true
check "tag push ignores version.txt"            push               tag    v0.59.0       0.57.0        "$std" 0   v0.57.0  true
check "manual dispatch, release not published"  workflow_dispatch  branch main          0.59.0        "$std" 0   v0.57.0  false
check "pull request never holds"                pull_request       branch main          0.59.0        "$std" 0   v0.57.0  false

# A published prerelease is never the root tree, but it is published: its own
# tag push and an rc version.txt don't hold the deploy for good.
check "a published rc is not latest"            push               branch main          0.57.0        "$std" 0   v0.57.0  false
check "an rc's tag push deploys once published" push               tag    v0.58.0-rc.1  0.58.0-rc.1   "$std" 0   v0.57.0  false
check "an rc's version.txt, published"          push               branch main          0.58.0-rc.1   "$std" 0   v0.57.0  false
rc_only=$(list rc-only "v0.58.0-rc.1 true")
check "only a prerelease published: main"       push               branch main          0.58.0-rc.1   "$rc_only" 0 main    false

# The newest stable release with the site is latest; a draft (absent) is not,
# and nor is a stable release whose tree has no site.
new=$(list new "v0.60.0 false" "v0.58.0 false" "v0.58.0-rc.1 true" "v0.57.0 false")
check "newest stable release with the site"     push               branch main          0.58.0        "$new" 0   v0.58.0  false
check "a draft is never latest"                 push               branch main          0.59.0        "$std" 0   v0.57.0  true

# A failed or malformed read fails rather than build an older root.
: >"$work/empty"
check "empty release listing fails"             push               branch main          0.57.0        "$work/empty" 1 -   -
check "missing release listing fails"           push               branch main          0.57.0        "$work/none"  1 -   -
bad=$(list bad "v0.57.0")
check "a line without its prerelease flag fails" push              branch main          0.57.0        "$bad" 1   -        -

# A missing GITHUB_OUTPUT fails rather than leave the deploy job's condition
# empty, which it would read as "not pending".
got_exit=0
(cd "$repo" && env -u GITHUB_OUTPUT GITHUB_EVENT_NAME=push GITHUB_REF_TYPE=branch GITHUB_REF_NAME=main \
  bash "$script" "$std" 0.59.0) >/dev/null 2>&1 || got_exit=$?
if [ "$got_exit" -ne 1 ]; then
  echo "FAIL: unset GITHUB_OUTPUT: exit ${got_exit} (want 1)"
  failed=1
else
  echo "ok: unset GITHUB_OUTPUT fails"
fi

# Usage errors exit 2.
got_exit=0
GITHUB_OUTPUT="$work/output" bash "$script" "$std" >/dev/null 2>&1 || got_exit=$?
if [ "$got_exit" -ne 2 ]; then
  echo "FAIL: one argument: exit ${got_exit} (want 2)"
  failed=1
else
  echo "ok: one argument is a usage error"
fi

if [ "$failed" -ne 0 ]; then
  echo "docs-release-refs: FAILED"
  exit 1
fi
echo "docs-release-refs: all cases passed"
