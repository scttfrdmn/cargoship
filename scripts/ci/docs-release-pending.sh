#!/usr/bin/env bash
# scripts/ci/docs-release-pending.sh
#
# Decides whether a Deploy Documentation run deploys or only builds (#898,
# #3119), and writes release_pending=true|false to $GITHUB_OUTPUT.
#
# Usage: docs-release-pending.sh PUBLISHED_FILE VERSION
#
#   PUBLISHED_FILE  the published (non-draft) release tags, one per line, from
#                   the run's ONE release read: the same read the root tree's
#                   "latest" comes from. A second read, of the release or of
#                   its Release run, could see a publish the first missed, and
#                   deploy the release's commit with the previous root.
#   VERSION         internal/version/version.txt at the commit, or empty.
#
# Reads GITHUB_EVENT_NAME, GITHUB_REF_TYPE and GITHUB_REF_NAME.
#
# GitHub Pages serves a commit's FIRST deployment: a later deploy of the same
# commit is marked active but not served (#898). So a commit that a pending
# release will deploy, once the Release workflow publishes it and starts a
# docs deploy of main, must not be deployed before then with the previous
# release's root tree. The release is pending, and the run only builds, when:
#
#   - a tag push's tag has no published release. Its draft waits on the
#     real-AWS lane, so in practice every tag-push run only builds.
#   - a main push's version.txt names a release that isn't published: its tag
#     isn't pushed yet (the release-prep merge comes first), the tag's Release
#     run hasn't made the draft yet, or the draft is waiting, failed or
#     abandoned. The decision doesn't tell these apart, and doesn't need to:
#     none of them may deploy. A failed candidate's draft can still be
#     published by re-running its failed jobs, so it holds main's deploys
#     until it's published. So does a tag whose draft was deleted, since a tag
#     with no release looks the same as one whose draft isn't made yet.
#
# Only a published release, or a main push with no version, lets a push
# deploy. A manual dispatch, which is how the Release workflow deploys after
# it publishes, always deploys.
#
# Exit codes: 0 = decided; 1 = no published release in PUBLISHED_FILE (the read
# failed or came back empty), or GITHUB_OUTPUT is unset; 2 = usage error.

set -euo pipefail

if [ "$#" -ne 2 ]; then
  echo "usage: $0 PUBLISHED_FILE VERSION" >&2
  exit 2
fi
published_file=$1
version=$2

if [ -z "${GITHUB_OUTPUT:-}" ]; then
  echo "::error::GITHUB_OUTPUT is not set" >&2
  exit 1
fi
if ! grep -q '[^[:space:]]' "$published_file" 2>/dev/null; then
  echo "::error::no published release found: the release listing failed or is empty"
  exit 1
fi

tag=""
case "${GITHUB_EVENT_NAME:-}:${GITHUB_REF_TYPE:-}" in
  push:tag) tag=${GITHUB_REF_NAME:-} ;;
  push:branch)
    if [ -n "$version" ]; then
      tag="v${version}"
    fi
    ;;
esac

pending=false
if [ -n "$tag" ] && ! grep -Fxq -- "$tag" "$published_file"; then
  pending=true
  echo "::notice::Release ${tag} is not published (its tag isn't pushed yet, its draft isn't made yet, or the draft hasn't been published): building only. The Release workflow deploys the docs once it publishes it (#3119, #898)."
fi
echo "release_pending=${pending}" >>"$GITHUB_OUTPUT"
