#!/usr/bin/env bash
# Generate cross-version archive fixtures from ACTUAL RELEASED BINARIES (#322,
# #2007).
#
# The point of these fixtures is to test backward readability: an archive written
# by an older CargoShip must still restore under current code. That only means
# something if the archive was produced by the OLD code. Reconstructing one with
# today's writer would share today's bugs and pass vacuously — so this script
# downloads the real published binary for each version from GitHub Releases and
# has IT do the writing.
#
# What it produces, per version, under tests/e2e/testdata/archives/v<X.Y.Z>/:
#   direct/   — the direct-upload layout (files stored as individual objects)
#   chunked/  — the sharded tar.zst layout
# and, for the releases extraFixtureSets in tests/e2e/crossversion_gen_test.go
# names, chain/, compacted/, balanced/, encrypted/ or encrypted-direct/.
# Each is a verbatim copy of the S3 object tree, so the readability test can
# serve it back from the emulator exactly as it was written.
#
# A released binary is an AWS client, so this script never runs one: it only
# downloads them. The Go generator runs each one against the in-process
# emulator with an environment built from nothing (temporary HOME and XDG
# directories, empty AWS config and credentials files, dummy credentials, the
# emulator as the only endpoint, and a proxy that fails and records anything
# else), checks its --version there, and fails on any request that didn't go to
# the emulator.
#
# Usage:
#   bash scripts/gen-archive-fixtures.sh                 # all default versions
#   bash scripts/gen-archive-fixtures.sh v0.19.0         # just one (at release)
#
# Add a call for the new version at each release; the readability test picks up
# any directory it finds, so no test edit is needed. A release that changes the
# archive format or layout also goes in DEFAULT_VERSIONS.
set -euo pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$REPO_ROOT" || exit 1

# Versions to capture. v0.14.0 is the oldest kept: it is the first release with
# the current manifest v2.0 writer, so it is the oldest archive shape the format
# spec still promises to read. From v0.19.0 on, one release per format or layout
# change (#2007): v0.24.0 format 2.1 (frames), v0.30.0 encrypted manifests bound
# to their upload (#568), v0.31.0 format 2.2 and the first compaction, v0.44.0
# direct objects under files/ (#1020) and a working balance, and v0.51.1 format
# 2.3, the newest.
DEFAULT_VERSIONS=(v0.14.0 v0.15.0 v0.16.1 v0.17.1 v0.18.0 v0.24.0 v0.30.0 v0.31.0 v0.44.0 v0.51.1)

if [ "$#" -gt 0 ]; then
  VERSIONS=("$@")
else
  VERSIONS=("${DEFAULT_VERSIONS[@]}")
fi

command -v gh >/dev/null || { echo "gh CLI required" >&2; exit 1; }
command -v go >/dev/null || { echo "go required" >&2; exit 1; }

# Host platform, to pick the right release asset.
case "$(uname -s)" in
  Darwin) os=darwin ;;
  Linux)  os=linux ;;
  *) echo "unsupported OS: $(uname -s)" >&2; exit 1 ;;
esac
case "$(uname -m)" in
  arm64|aarch64) arch=arm64 ;;
  x86_64|amd64)  arch=x86_64 ;;
  *) echo "unsupported arch: $(uname -m)" >&2; exit 1 ;;
esac

bindir="$(mktemp -d)"
trap 'rm -rf "$bindir"' EXIT

echo "Fetching released binaries for ${os}/${arch}..."
for v in "${VERSIONS[@]}"; do
  bare="${v#v}"
  asset="cargoship_${bare}_${os}_${arch}.tar.gz"
  echo "  $v → $asset"
  gh release download "$v" -p "$asset" -D "$bindir" --clobber
  mkdir -p "$bindir/$v"
  tar xzf "$bindir/$asset" -C "$bindir/$v"
  # The generator checks the binary reports the version asked for, in the
  # isolated environment: running it here would give it this shell's.
done

echo
echo "Driving each binary against the emulator to capture archives..."

# The capture itself needs an S3 endpoint and the SDK, so it lives in Go beside
# the emulator harness. CARGOSHIP_FIXTURE_BINDIR tells it where the binaries are.
CARGOSHIP_FIXTURE_BINDIR="$bindir" \
CARGOSHIP_FIXTURE_VERSIONS="${VERSIONS[*]}" \
  go test -tags e2e ./tests/e2e/ -run TestGenerateArchiveFixtures -v -timeout 30m

echo
echo "Fixtures written under tests/e2e/testdata/archives/. Commit them, then run:"
echo "  go test -tags e2e ./tests/e2e/ -run TestCrossVersionArchiveReadability -v"
