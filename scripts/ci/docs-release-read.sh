#!/usr/bin/env bash
# scripts/ci/docs-release-read.sh
#
# The one release read of a Deploy Documentation run (#3119, #898). Lists the
# repository's published (non-draft) releases and writes them to OUT_FILE, one
# per line as "<tag> <prerelease>", where <prerelease> is true or false.
# scripts/ci/docs-release-refs.sh then takes both the root tree's "latest" and
# whether the run deploys from that one file.
#
# Usage: docs-release-read.sh OUT_FILE [RELEASE_TAG]
#
#   RELEASE_TAG  set when the Release workflow starts the run after publishing
#                that release. The read must then list it: a listing that lags
#                the publish would build the root tree from the previous
#                release, and that deploy would be main's commit's first, which
#                GitHub Pages keeps serving (#898). So the read is retried, with
#                the delays in DOCS_RELEASE_READ_DELAYS (seconds, default
#                "10 20 40 80"), and when the release is still missing, or the
#                listing still fails, the run fails rather than deploy.
#
# Without RELEASE_TAG (a push, or a dispatch by hand) there is one read, and a
# failed listing fails the run.
#
# Reads GITHUB_REPOSITORY. Calls gh, which needs GH_TOKEN.
#
# Exit codes: 0 = OUT_FILE written; 1 = the listing failed, or RELEASE_TAG
# never showed as published; 2 = usage error, or a RELEASE_TAG that isn't
# vX.Y.Z or vX.Y.Z-PRERELEASE (refused unread, and not echoed).

set -euo pipefail

if [ "$#" -lt 1 ] || [ "$#" -gt 2 ] || [ -z "$1" ]; then
  echo "usage: $0 OUT_FILE [RELEASE_TAG]" >&2
  exit 2
fi
out=$1
want=${2:-}
# A dispatch by hand can pass any string as release_tag, and the tag is then
# named in the run's messages, so refuse anything but a release tag before
# using it, without echoing it. The pattern is release-tag-ok.sh's.
here=$(cd "$(dirname "$0")" && pwd)
if [ -n "$want" ]; then
  if ! bash "$here/release-tag-ok.sh" "$want"; then
    echo "::error::RELEASE_TAG is not a release tag (vX.Y.Z or vX.Y.Z-PRERELEASE), so it isn't used"
    exit 2
  fi
fi
if [ -z "${GITHUB_REPOSITORY:-}" ]; then
  echo "::error::GITHUB_REPOSITORY is not set" >&2
  exit 1
fi

read -r -a delays <<<"${DOCS_RELEASE_READ_DELAYS-10 20 40 80}"
tmp="${out}.partial"
err="${out}.err"
trap 'rm -f "$tmp" "$err"' EXIT

attempt=0
while :; do
  attempt=$((attempt + 1))
  if gh release list -R "$GITHUB_REPOSITORY" --exclude-drafts --limit 1000 \
    --json tagName,isPrerelease --jq '.[] | "\(.tagName) \(.isPrerelease)"' >"$tmp" 2>"$err"; then
    if [ -z "$want" ] || awk -v t="$want" '$1 == t { found = 1 } END { exit !found }' "$tmp"; then
      break
    fi
    why="release ${want} is not listed as published"
  else
    why="the release listing failed: $(tr '\n' ' ' <"$err" | cut -c1-300)"
    if [ -z "$want" ]; then
      echo "::error::${why}"
      exit 1
    fi
  fi
  if [ "$attempt" -gt "${#delays[@]}" ]; then
    echo "::error title=Docs not deployed::${why}, after ${attempt} reads. Not deploying: the root tree would be the previous release's, and GitHub Pages would keep serving it for this commit (#3119, #898). Once ${want} shows as published, run Deploy Documentation again with release_tag=${want}."
    exit 1
  fi
  delay=${delays[$((attempt - 1))]}
  echo "Release read ${attempt}: ${why}. Reading again in ${delay}s."
  sleep "$delay"
done
mv "$tmp" "$out"
