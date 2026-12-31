#!/usr/bin/env bash
# scripts/ci/test-docs-release-pending.sh
#
# Tests scripts/ci/docs-release-pending.sh, which decides whether a Deploy
# Documentation run deploys or only builds (#898, #3119). A wrong "deploy"
# serves the previous release's root tree for a commit until another commit
# deploys, and nothing on a run's page shows it, so each case checks the
# decision and the exit code.
#
# Exit codes: 0 = every case passed; 1 = a case failed.

set -euo pipefail

here=$(cd "$(dirname "$0")" && pwd)
script="$here/docs-release-pending.sh"
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
failed=0

# v0.58.0 is published; v0.59.0 is not (a draft, a tag without a release, or
# no tag yet all look the same to the script: absent from the published list).
printf '%s\n' v0.58.0 v0.57.0 v0.56.1 >"$work/published"
: >"$work/empty"

# check NAME EVENT REF_TYPE REF_NAME VERSION PUBLISHED_FILE WANT_EXIT WANT_PENDING
# WANT_PENDING is "true", "false", or "-" for a case that must write nothing.
check() {
  local name=$1 event=$2 ref_type=$3 ref_name=$4 version=$5 published=$6
  local want_exit=$7 want_pending=$8 out got_exit got_pending
  out="$work/output"
  : >"$out"
  got_exit=0
  GITHUB_OUTPUT="$out" GITHUB_EVENT_NAME="$event" GITHUB_REF_TYPE="$ref_type" \
    GITHUB_REF_NAME="$ref_name" bash "$script" "$published" "$version" \
    >"$work/stdout" 2>&1 || got_exit=$?
  got_pending=$(sed -n 's/^release_pending=//p' "$out")
  [ -n "$got_pending" ] || got_pending="-"
  if [ "$got_exit" -ne "$want_exit" ] || [ "$got_pending" != "$want_pending" ]; then
    echo "FAIL: ${name}: exit ${got_exit} (want ${want_exit}), release_pending=${got_pending} (want ${want_pending})"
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

p="$work/published"
# name                                          event              type   ref_name  version  file          exit pending
check "main push, release published"            push               branch main      0.58.0   "$p"          0    false
check "main push, release not published"        push               branch main      0.59.0   "$p"          0    true
check "main push, no version"                   push               branch main      ""       "$p"          0    false
check "main push, version is a prefix of one"   push               branch main      0.58     "$p"          0    true
check "main push, version not a whole line"     push               branch main      0.5      "$p"          0    true
check "tag push, release published"             push               tag    v0.58.0   0.58.0   "$p"          0    false
check "tag push, release not published"         push               tag    v0.59.0   0.59.0   "$p"          0    true
check "tag push ignores version.txt"            push               tag    v0.59.0   0.58.0   "$p"          0    true
check "manual dispatch, release not published"  workflow_dispatch  branch main      0.59.0   "$p"          0    false
check "pull request never holds"                pull_request       branch main      0.59.0   "$p"          0    false
check "empty release listing fails"             push               branch main      0.58.0   "$work/empty" 1    -
check "missing release listing fails"           push               branch main      0.58.0   "$work/none"  1    -

# A missing GITHUB_OUTPUT fails rather than leave the deploy job's condition
# empty, which it would read as "not pending".
got_exit=0
env -u GITHUB_OUTPUT GITHUB_EVENT_NAME=push GITHUB_REF_TYPE=branch GITHUB_REF_NAME=main \
  bash "$script" "$p" 0.59.0 >/dev/null 2>&1 || got_exit=$?
if [ "$got_exit" -ne 1 ]; then
  echo "FAIL: unset GITHUB_OUTPUT: exit ${got_exit} (want 1)"
  failed=1
else
  echo "ok: unset GITHUB_OUTPUT fails"
fi

# Usage errors exit 2.
got_exit=0
GITHUB_OUTPUT="$work/output" bash "$script" "$p" >/dev/null 2>&1 || got_exit=$?
if [ "$got_exit" -ne 2 ]; then
  echo "FAIL: one argument: exit ${got_exit} (want 2)"
  failed=1
else
  echo "ok: one argument is a usage error"
fi

if [ "$failed" -ne 0 ]; then
  echo "docs-release-pending: FAILED"
  exit 1
fi
echo "docs-release-pending: all cases passed"
