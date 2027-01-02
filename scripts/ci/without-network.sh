#!/usr/bin/env bash
# Run a command where no packet can leave the machine but to loopback
# (#3235), the OS-level backstop to internal/testenv's network block, in CI
# and locally. The block works only for code that takes its proxy from
# HTTPS_PROXY and its kin, and the static guard
# (TestChildEnvsComeFromTheEnvironment) is a second line against accidental
# forms, not a proof. The OS is the guarantee: whatever the code does, it
# can't reach a host. The in-process emulator and every httptest server are
# on loopback, so the tests run as before.
#
# Linux: a network namespace with loopback alone, and a mount namespace of
# its own (unshare --mount, whose propagation is private: the host sees none
# of its mounts). A network namespace stops packets, not local IPC: a Unix
# socket reached by its path is the same socket in every namespace. So the
# command runs under setpriv --no-new-privs, so sudo and every other setuid
# program can't gain root, and /dev/null is bound over the docker socket,
# /var/run/docker.sock and any DOCKER_HOST names, since a container the
# daemon starts can have the host's network. DOCKER_HOST is unset. Other
# Unix sockets still cross the namespace, D-Bus's system bus among them: the
# namespace doesn't stop a process asking a daemon outside it to act for it.
#   - Under GitHub Actions the namespace is made with sudo: Ubuntu 24.04
#     restricts unprivileged user namespaces.
#   - Elsewhere it tries an unprivileged user namespace first (unshare
#     --user, with util-linux's --map-user to run the command as the
#     caller, not as the namespace's root), then sudo -n, and refuses if
#     neither works.
#   - CARGOSHIP_NETNS_VIA=userns or =sudo takes that way alone (CI checks
#     the unprivileged one).
#
# macOS: sandbox-exec, with a profile that denies every outbound connection
# but to loopback and to Unix sockets under the temp directory, as tests
# make. That denies the resolver daemon's socket (mDNSResponder), which
# would look a name up from outside the sandbox, and the docker sockets;
# GODEBUG=netdns=go has Go resolve names itself, so localhost still resolves
# from /etc/hosts, and DOCKER_HOST is unset. Loopback is the host's own
# there: a daemon listening on it that acts for its client (a local proxy,
# a docker daemon on tcp://localhost) is still reached, and so are mach
# services, which the profile doesn't deny.
#
# Before the command, it proves the sandbox is in effect: internal/testenv's
# TestNoNetworkButLoopback, run inside it, must see the dial to
# 192.0.2.1:443 (TEST-NET-1) refused at once ("network is unreachable" on
# Linux, "operation not permitted" on macOS), a lookup of a name under
# .invalid fail because no resolver can be reached, localhost resolve and
# loopback answer; on Linux, sudo -n true fail and the docker socket not
# answer; on macOS, the docker socket and mDNSResponder's not answer. On a
# Linux host, CI's control gets a timeout and NXDOMAIN instead, sudo
# succeeds and the socket answers, with no real host reached in either. If
# the sandbox can't be made, or the check fails, this fails: it never runs
# the command with the network, and never falls back to running it without.
#
# There is no network inside, so the caller fills the module cache first
# (go mod download), outside it. Inside, GOPROXY=off and GOTOOLCHAIN=local,
# so a module or toolchain the cache lacks fails at once rather than
# waiting on a dial.
#
# Usage: scripts/ci/without-network.sh <command> [args...]
#        scripts/ci/without-network.sh --can-run
#          exits 0 if it can make the sandbox here, and names the way; the
#          pre-commit hook asks, to warn on a Linux box with no namespaces.
set -euo pipefail

self=$(realpath "$0")

refuse() {
  echo "without-network: $*; refusing to run the command with the network" >&2
  exit 1
}

case "${1:-}" in
  --as-root)
    # Linux, in the new namespaces, as root (sudo) or as the user
    # namespace's root (userns): bring loopback up and mask the docker
    # sockets, then run the rest as the caller, unable to gain privileges,
    # with the caller's environment as envfile holds it, less DOCKER_HOST.
    via=$2 envfile=$3 uid=$4 gid=$5
    shift 5
    ip link set lo up
    mapfile -d '' -t given <"$envfile"
    vars=()
    sockets=(/var/run/docker.sock)
    for kv in "${given[@]}"; do
      case "$kv" in
        DOCKER_HOST=unix://*) sockets+=("${kv#DOCKER_HOST=unix://}") ;;
        DOCKER_HOST=*) ;;
        *) vars+=("$kv") ;;
      esac
    done
    for sock in "${sockets[@]}"; do
      if [ -e "$sock" ]; then
        mount --bind /dev/null "$sock"
      fi
    done
    inner=(env -i "${vars[@]}" GOPROXY=off GOTOOLCHAIN=local CARGOSHIP_CI_NETNS=1 bash "$self" --as-caller "$@")
    case "$via" in
      sudo) exec setpriv --reuid="$uid" --regid="$gid" --init-groups --no-new-privs -- "${inner[@]}" ;;
      userns) exec unshare --user --map-user="$uid" --map-group="$gid" -- setpriv --no-new-privs -- "${inner[@]}" ;;
    esac
    refuse "unknown way $via"
    ;;
  --as-caller)
    shift
    root=$(git rev-parse --show-toplevel)
    echo "without-network: checking that the sandbox has loopback alone, and no way around it" >&2
    go -C "$root" test -count=1 -v -run '^TestNoNetworkButLoopback$' ./internal/testenv/ >&2
    exec "$@"
    ;;
esac

# linux_way names how this Linux box can make the namespaces: userns, sudo
# or none.
linux_way() {
  case "${CARGOSHIP_NETNS_VIA:-}" in
    userns | sudo)
      echo "$CARGOSHIP_NETNS_VIA"
      return
      ;;
    "") ;;
    *) refuse "CARGOSHIP_NETNS_VIA is ${CARGOSHIP_NETNS_VIA}, want userns or sudo" ;;
  esac
  if [ "${GITHUB_ACTIONS:-}" = true ]; then
    echo sudo
  elif grep -q -- --map-user <<<"$(unshare --help 2>/dev/null)" &&
    unshare --user --map-root-user --net --mount -- true 2>/dev/null; then
    echo userns
  elif sudo -n true 2>/dev/null; then
    echo sudo
  else
    echo none
  fi
}

# darwin_profile is the sandbox-exec profile: no outbound connection but to
# loopback and to Unix sockets under tmp. A sandbox strips the setuid and
# setgid bits from a chmod unless file-write-setugid is allowed, which the
# tests of the manifest's mode bits need; a set-user-ID file of the caller's
# own gains nothing over the caller.
darwin_profile() {
  local tmp=$1
  cat <<EOF
(version 1)
(allow default)
(allow file-write-setugid)
(deny network-outbound)
(allow network-outbound (remote ip "localhost:*"))
(allow network-outbound (remote unix-socket (subpath "$tmp")))
(deny network-outbound (remote unix-socket (path-literal "/private/var/run/mDNSResponder")))
EOF
}

os=$(uname -s)
if [ "${1:-}" = --can-run ]; then
  case "$os" in
    Linux)
      way=$(linux_way)
      [ "$way" != none ] || refuse "this box can make no network namespace (no unprivileged user namespace with unshare --map-user, and no sudo -n)"
      echo "without-network: can run here, by $way"
      ;;
    Darwin)
      command -v sandbox-exec >/dev/null || refuse "sandbox-exec isn't on PATH"
      sandbox-exec -p "$(darwin_profile /private/tmp)" /usr/bin/true || refuse "sandbox-exec refused its profile"
      echo "without-network: can run here, by sandbox-exec"
      ;;
    *) refuse "no sandbox for $os" ;;
  esac
  exit 0
fi
if [ $# -eq 0 ]; then
  echo "usage: scripts/ci/without-network.sh <command> [args...]" >&2
  exit 2
fi

case "$os" in
  Linux)
    way=$(linux_way)
    envfile=$(mktemp)
    trap 'rm -f "$envfile"' EXIT
    env -0 >"$envfile"
    case "$way" in
      sudo) sudo unshare --net --mount -- bash "$self" --as-root sudo "$envfile" "$(id -u)" "$(id -g)" "$@" ;;
      userns) unshare --user --map-root-user --net --mount -- bash "$self" --as-root userns "$envfile" "$(id -u)" "$(id -g)" "$@" ;;
      *) refuse "this box can make no network namespace (no unprivileged user namespace with unshare --map-user, and no sudo -n)" ;;
    esac
    ;;
  Darwin)
    command -v sandbox-exec >/dev/null || refuse "sandbox-exec isn't on PATH"
    tmp=$(cd "${TMPDIR:-/tmp}" && pwd -P)
    case "$tmp" in
      *'"'* | *\\*) refuse "the temp directory $tmp has a quote or backslash the profile can't hold" ;;
    esac
    exec sandbox-exec -p "$(darwin_profile "$tmp")" \
      env -u DOCKER_HOST GOPROXY=off GOTOOLCHAIN=local GODEBUG="${GODEBUG:+$GODEBUG,}netdns=go" CARGOSHIP_CI_NETNS=1 \
      bash "$self" --as-caller "$@"
    ;;
  *) refuse "no sandbox for $os" ;;
esac
