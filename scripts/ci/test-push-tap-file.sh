#!/usr/bin/env bash
# scripts/ci/test-push-tap-file.sh
#
# Tests scripts/ci/push-tap-file.sh against a stub gh that records its calls.
# The script runs only in release.yml's channels job, after a release is
# published (#3119), so a mistake in it surfaces only as a cask or Scoop
# manifest that didn't publish. Each case checks its exit code and the call
# that writes the file: none for an unchanged file, one without sha for a new
# file, one with the repository's sha for a changed one, and none when the read
# fails for another reason than a 404.
#
# Exit codes: 0 = every case passed; 1 = a case failed.

set -euo pipefail

here=$(cd "$(dirname "$0")" && pwd)
script="$here/push-tap-file.sh"
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
failed=0

mkdir "$work/bin"
# The stub answers the read from $STUB_READ ("404", "error", or a blob SHA),
# and records every call's arguments, one per line, in $STUB_LOG.
cat >"$work/bin/gh" <<'STUB'
#!/usr/bin/env bash
printf '%s\n' "$@" '--' >>"$STUB_LOG"
if [ "$1" = api ] && [ "$2" = "-X" ]; then
  echo "c0ffee"
  exit 0
fi
case "$STUB_READ" in
  404) echo "gh: Not Found (HTTP 404)" >&2; exit 1 ;;
  error) echo "gh: Server Error (HTTP 502)" >&2; exit 1 ;;
  *) echo "$STUB_READ" ;;
esac
STUB
chmod +x "$work/bin/gh"

file="$work/cargoship.rb"
printf 'cask "cargoship" do\nend\n' >"$file"
blob=$(git hash-object "$file")

# check NAME READ WANT_EXIT WANT_PUT WANT_SHA: with the read answering READ,
# the script exits WANT_EXIT; it writes the file when WANT_PUT is "put", with
# sha=WANT_SHA when that isn't empty.
check() {
  local name=$1 read=$2 want_exit=$3 want_put=$4 want_sha=$5 rc=0
  : >"$work/log"
  STUB_READ=$read STUB_LOG="$work/log" PATH="$work/bin:$PATH" GH_TOKEN=test \
    bash "$script" owner/tap Casks/cargoship.rb "$file" "Brew cask update for cargoship version v0.0.0" \
    >"$work/out" 2>&1 || rc=$?
  if [ "$rc" -ne "$want_exit" ]; then
    echo "FAIL $name: exit $rc, want $want_exit"
    sed 's/^/  /' "$work/out"
    failed=1
  fi
  if [ "$want_put" = put ]; then
    if ! grep -qxF -- "PUT" "$work/log"; then
      echo "FAIL $name: no write"
      failed=1
    fi
    if ! grep -qxF -- "message=Brew cask update for cargoship version v0.0.0" "$work/log"; then
      echo "FAIL $name: the write has no commit message"
      failed=1
    fi
    if ! grep -qxF -- "content=$(base64 <"$file" | tr -d '\n')" "$work/log"; then
      echo "FAIL $name: the write doesn't hold the file"
      failed=1
    fi
    if [ -n "$want_sha" ] && ! grep -qxF -- "sha=$want_sha" "$work/log"; then
      echo "FAIL $name: the write has no sha=$want_sha"
      failed=1
    fi
    if [ -z "$want_sha" ] && grep -q '^sha=' "$work/log"; then
      echo "FAIL $name: a new file's write has a sha"
      failed=1
    fi
  elif grep -qxF -- "PUT" "$work/log"; then
    echo "FAIL $name: wrote the file"
    failed=1
  fi
}

check "new file" 404 0 put ""
check "changed file" 1111111111111111111111111111111111111111 0 put 1111111111111111111111111111111111111111
check "unchanged file" "$blob" 0 none ""
check "read error" error 1 none ""

# No token, or no file, is an error before any call.
: >"$work/log"
if STUB_READ=404 STUB_LOG="$work/log" PATH="$work/bin:$PATH" GH_TOKEN="" \
  bash "$script" owner/tap Casks/cargoship.rb "$file" msg >/dev/null 2>&1; then
  echo "FAIL empty token: exit 0, want 1"
  failed=1
fi
if STUB_READ=404 STUB_LOG="$work/log" PATH="$work/bin:$PATH" GH_TOKEN=test \
  bash "$script" owner/tap Casks/cargoship.rb "$work/missing.rb" msg >/dev/null 2>&1; then
  echo "FAIL missing file: exit 0, want 1"
  failed=1
fi
if [ -s "$work/log" ]; then
  echo "FAIL empty token or missing file: called gh"
  failed=1
fi
rc=0
bash "$script" owner/tap >/dev/null 2>&1 || rc=$?
if [ "$rc" -ne 2 ]; then
  echo "FAIL too few arguments: exit $rc, want 2"
  failed=1
fi

if [ "$failed" -ne 0 ]; then
  echo "push-tap-file.sh: some cases failed"
  exit 1
fi
echo "✅ push-tap-file.sh: all cases passed"
