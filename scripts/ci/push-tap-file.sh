#!/usr/bin/env bash
# scripts/ci/push-tap-file.sh
#
# Commits one file to a Homebrew tap or Scoop bucket repository through the
# GitHub Contents API, as goreleaser does when it publishes a cask or a
# manifest, and with its author. release.yml's channels job runs it once the
# release is published (#3119): goreleaser writes the files to dist/ only
# (skip_upload: true), since a draft may now stay unpublished.
#
# A file already the same in the repository is left alone, so a re-run of the
# job commits nothing twice.
#
# Usage: GH_TOKEN=<tap token> scripts/ci/push-tap-file.sh OWNER/REPO PATH FILE MESSAGE
#   OWNER/REPO  the tap or bucket repository
#   PATH        the file's path in it (Casks/cargoship.rb, cargoship.json)
#   FILE        the local file to commit
#   MESSAGE     the commit message
#
# Exit codes: 0 = committed, or already the same; 1 = error; 2 = usage error.

set -euo pipefail

if [ "$#" -ne 4 ]; then
  echo "usage: $0 OWNER/REPO PATH FILE MESSAGE" >&2
  exit 2
fi
repo=$1 path=$2 file=$3 msg=$4

if [ -z "${GH_TOKEN:-}" ]; then
  echo "::error::GH_TOKEN is empty: the token for ${repo} is not set" >&2
  exit 1
fi
if [ ! -s "$file" ]; then
  echo "::error::${file} is missing or empty" >&2
  exit 1
fi

# The repository's blob SHA of the file, empty when it isn't there yet. A
# 404 is "not there"; any other error stops here rather than writing blind.
remote_sha=""
if ! out=$(gh api "repos/${repo}/contents/${path}" --jq .sha 2>&1); then
  case "$out" in
    *"Not Found"*|*"HTTP 404"*) remote_sha="" ;;
    *) echo "::error::read ${repo}/${path}: ${out}" >&2; exit 1 ;;
  esac
else
  remote_sha=$out
fi

local_sha=$(git hash-object "$file")
if [ "$remote_sha" = "$local_sha" ]; then
  echo "${repo}/${path} is already this file (${local_sha}); nothing to commit"
  exit 0
fi

args=(
  -X PUT "repos/${repo}/contents/${path}"
  -f "message=${msg}"
  -f "content=$(base64 < "$file" | tr -d '\n')"
  -f "committer[name]=goreleaserbot"
  -f "committer[email]=bot@goreleaser.com"
)
if [ -n "$remote_sha" ]; then
  args+=(-f "sha=${remote_sha}")
fi
commit=$(gh api "${args[@]}" --jq .commit.sha)
echo "committed ${path} to ${repo}: ${commit}"
