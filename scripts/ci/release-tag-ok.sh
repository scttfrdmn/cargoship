#!/usr/bin/env bash
# scripts/ci/release-tag-ok.sh
#
# The one release-tag pattern (#3119): vX.Y.Z, or vX.Y.Z-PRERELEASE where
# PRERELEASE is letters, digits, dots and hyphens (v0.58.0-rc.1,
# v0.58.0-rc-1). Build metadata (+...) is refused: our tags never carry it.
#
# Usage: release-tag-ok.sh TAG
#
# Exits 0 when TAG matches and 2 when it doesn't (or no single TAG is given).
# It prints nothing, so a caller can refuse a tag without echoing it.
#
# Every check of a release tag calls this script and keeps no copy of the
# pattern: release.yml's first step after checkout, before goreleaser builds
# anything, so a tag the later checks would refuse never gets a draft; the
# real-AWS lane's guard and attach-report; and docs-release-read.sh.
# test-docs-release-read.sh pins the cases and that ordering.

set -euo pipefail

if [ "$#" -ne 1 ]; then
  exit 2
fi
tag_re='^v[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?$'
if [[ $1 =~ $tag_re ]]; then
  exit 0
fi
exit 2
