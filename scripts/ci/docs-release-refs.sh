#!/usr/bin/env bash
# scripts/ci/docs-release-refs.sh
#
# Resolves a Deploy Documentation run's root tree and decides whether the run
# deploys (#898, #3119). Writes latest_ref=<ref> and release_pending=true|false
# to $GITHUB_OUTPUT.
#
# Usage: docs-release-refs.sh RELEASES_FILE VERSION
#
#   RELEASES_FILE  the published (non-draft) releases, one per line as
#                  "<tag> <prerelease>", from the run's ONE release read
#                  (scripts/ci/docs-release-read.sh). Both outputs come from
#                  it: a second read could see a publish the first missed, and
#                  the run would deploy the release's commit with the previous
#                  root.
#   VERSION        internal/version/version.txt at the commit, or empty.
#
# Reads GITHUB_EVENT_NAME, GITHUB_REF_TYPE and GITHUB_REF_NAME, and the tags of
# the git repository it runs in, which must be fetched after the read.
#
# latest_ref, the root tree, is the newest published STABLE release whose tree
# has the VitePress site, or main when there is none. A prerelease is never
# latest: the root tree's install pins would name a version that brew and
# Scoop don't offer. A draft is never latest either: its pins would name a
# release nobody can download.
#
# GitHub Pages serves a commit's FIRST deployment: a later deploy of the same
# commit is marked active but not served (#898). So a commit that a pending
# release will deploy, once the Release workflow publishes it and starts a
# docs deploy of main, must not be deployed before then with the previous
# release's root tree. The release is pending, and the run only builds, when:
#
#   - a tag push's tag has no published release, prerelease or not. Its draft
#     waits on the real-AWS lane, so in practice every tag-push run only builds.
#   - a main push's version.txt names a release that isn't published: its tag
#     isn't pushed yet (the release-prep merge comes first), the tag's Release
#     run hasn't made the draft yet, or the draft is waiting, failed or
#     abandoned. The decision doesn't tell these apart, and doesn't need to:
#     none of them may deploy. A failed candidate's draft can still be
#     published by re-running its failed jobs, so it holds main's deploys
#     until it's published. So does a tag whose draft was deleted, since a tag
#     with no release looks the same as one whose draft isn't made yet.
#
# A published prerelease counts as published here, or an rc's version.txt
# would hold main's deploys for good. Only a published release, or a main
# push with no version, lets a push deploy. A manual dispatch, which is how
# the Release workflow deploys after it publishes, always deploys.
#
# Exit codes: 0 = decided; 1 = RELEASES_FILE lists no release (the read failed
# or came back empty) or has a malformed line, or GITHUB_OUTPUT is unset;
# 2 = usage error.

set -euo pipefail

if [ "$#" -ne 2 ]; then
  echo "usage: $0 RELEASES_FILE VERSION" >&2
  exit 2
fi
releases_file=$1
version=$2

if [ -z "${GITHUB_OUTPUT:-}" ]; then
  echo "::error::GITHUB_OUTPUT is not set" >&2
  exit 1
fi
if ! grep -q '[^[:space:]]' "$releases_file" 2>/dev/null; then
  echo "::error::no published release found: the release listing failed or is empty"
  exit 1
fi
if bad=$(grep -vnE '^[^[:space:]]+ (true|false)$' "$releases_file"); then
  echo "::error::malformed release listing line(s): ${bad}"
  exit 1
fi

# is_listed TAG [stable]: TAG is a published release (a stable one, with "stable").
is_listed() {
  awk -v t="$1" -v s="${2:-}" '$1 == t && (s == "" || $2 == "false") { found = 1 } END { exit !found }' "$releases_file"
}

latest_ref=main
while read -r tag; do
  if is_listed "$tag" stable && git cat-file -e "${tag}:docs/.vitepress/config.mts" 2>/dev/null; then
    latest_ref=$tag
    break
  fi
done < <(git tag -l 'v*' --sort=-v:refname)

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
if [ -n "$tag" ] && ! is_listed "$tag"; then
  pending=true
  echo "::notice::Release ${tag} is not published (its tag isn't pushed yet, its draft isn't made yet, or the draft hasn't been published): building only. The Release workflow deploys the docs once it publishes it (#3119, #898)."
fi

{
  echo "latest_ref=${latest_ref}"
  echo "release_pending=${pending}"
} >>"$GITHUB_OUTPUT"
echo "Latest (root) tree builds from: ${latest_ref}"
