#!/usr/bin/env bash
# Fetch the released cargoship binaries that the compat lane (tests/compat,
# #1444) runs, into the cache its tests read, before the tests (#3235). The
# tests run in testenv's network block, which has no exemption, so nothing
# in the test binary reaches GitHub: they read this cache, and a release not
# in it fails the test under CARGOSHIP_COMPAT_REQUIRE (as compat.yml sets),
# or skips it loudly.
#
# For each version, it downloads this host's release archive and the
# release's checksums.txt with gh, checks the archive's SHA-256 against it,
# and moves both into $CARGOSHIP_COMPAT_CACHE/<version>/ (default:
# cargoship-compat-releases under $TMPDIR, or /tmp, as the tests' default
# is). A version already there and intact is left as it is. The tests check
# every archive again.
#
# The versions are every "vX.Y.Z" string literal in tests/compat's Go
# files, where the lane names the releases it runs, or the arguments.
#
# Needs gh, authenticated (gh auth login, or GH_TOKEN).
#
# Usage: scripts/ci/compat-fetch.sh [version...]
set -euo pipefail

root=$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)
repo=scttfrdmn/cargoship
cache=${CARGOSHIP_COMPAT_CACHE:-${TMPDIR:-/tmp}/cargoship-compat-releases}

# This host's archive, as goreleaser names it and tests/compat's assetName
# asks for it.
case "$(uname -s)" in
  Linux) os=linux ;;
  Darwin) os=darwin ;;
  *)
    echo "compat-fetch: no release archive is published for $(uname -s)" >&2
    exit 1
    ;;
esac
case "$(uname -m)" in
  x86_64 | amd64) arch=x86_64 ;;
  arm64 | aarch64) arch=arm64 ;;
  *)
    echo "compat-fetch: no release archive is published for $(uname -m)" >&2
    exit 1
    ;;
esac

if [ $# -gt 0 ]; then
  versions=$(printf '%s\n' "$@")
else
  versions=$(cat "$root"/tests/compat/*.go | grep -vE '^[[:space:]]*//' |
    grep -oE '"v[0-9]+\.[0-9]+\.[0-9]+"' | tr -d '"' | sort -u)
fi
if [ -z "$versions" ]; then
  echo "compat-fetch: no versions found in tests/compat" >&2
  exit 1
fi

sha256() {
  if command -v sha256sum >/dev/null; then
    sha256sum "$1" | cut -d' ' -f1
  else
    shasum -a 256 "$1" | cut -d' ' -f1
  fi
}

# intact reports whether dir holds asset and a checksums.txt whose SHA-256
# for it matches.
intact() {
  local dir=$1 asset=$2 want
  [ -f "$dir/$asset" ] && [ -f "$dir/checksums.txt" ] || return 1
  want=$(awk -v a="$asset" '$2 == a { print $1 }' "$dir/checksums.txt")
  [ -n "$want" ] && [ "$(sha256 "$dir/$asset")" = "$want" ]
}

mkdir -p "$cache"
tmp=""
trap '[ -z "$tmp" ] || rm -rf "$tmp"' EXIT
for v in $versions; do
  asset="cargoship_${v#v}_${os}_${arch}.tar.gz"
  dir="$cache/$v"
  if intact "$dir" "$asset"; then
    echo "compat-fetch: $v: cached"
    continue
  fi
  tmp=$(mktemp -d "$cache/download-XXXXXX")
  gh release download "$v" --repo "$repo" --pattern "$asset" --pattern checksums.txt --dir "$tmp"
  if ! intact "$tmp" "$asset"; then
    echo "compat-fetch: $v: $asset doesn't match its release's checksums.txt" >&2
    exit 1
  fi
  mkdir -p "$dir"
  mv -f "$tmp/$asset" "$tmp/checksums.txt" "$dir/"
  rm -rf "$tmp"
  tmp=""
  echo "compat-fetch: $v: fetched $asset"
done
