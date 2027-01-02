#!/usr/bin/env bash
# Run a command in a network namespace that has loopback and nothing else
# (#3235), the OS-level backstop to internal/testenv's network block. The
# block works only for code that takes its proxy from HTTPS_PROXY and its
# kin, and the static guard (TestChildEnvsComeFromTheEnvironment) can't see
# every way a process gets its environment. In the namespace no packet
# leaves the machine, whatever the code does. The in-process emulator and
# every httptest server are on loopback, so the tests run as before.
#
# A network namespace stops packets, not local IPC: a Unix socket reached by
# its path is the same socket in every namespace. So the command can't go
# around it through root or a container either. It runs under setpriv
# --no-new-privs, so sudo and every other setuid program can't gain root,
# and in a mount namespace of its own (unshare --mount, whose propagation is
# private: the host sees none of its mounts), in which /dev/null is bound
# over the docker socket, /var/run/docker.sock and any DOCKER_HOST names,
# since a container the daemon starts can have the host's network.
# DOCKER_HOST is unset. Other Unix sockets still cross the namespace, D-Bus's
# system bus among them: the namespace doesn't stop a process asking a
# daemon outside it to act for it.
#
# Before the command, it proves the namespace is in effect: internal/testenv's
# TestNoNetworkButLoopback, run inside it, must see "network is unreachable"
# for 192.0.2.1:443 (TEST-NET-1), a lookup of a name under .invalid fail
# because no resolver can be reached, and loopback answer; and sudo -n true
# must fail, and the docker socket not answer. On the host, CI's control
# gets a timeout and NXDOMAIN instead, sudo succeeds and the socket answers,
# with no real host reached in either. If the runner refuses the namespace,
# or the check fails, this fails: it never runs the command with the
# network.
#
# The namespace has no network, so the caller fills the module cache first
# (go mod download), outside it. Inside, GOPROXY=off and GOTOOLCHAIN=local,
# so a module or toolchain the cache lacks fails at once rather than
# waiting on a dial.
#
# Linux only: it needs sudo, unshare, ip, mount and setpriv, as GitHub's ubuntu
# runners have. Ubuntu 24.04 restricts unprivileged user namespaces, so the
# namespace is made as root and the command runs as the caller, with the
# caller's environment. Local runs (macOS) keep the env block and the static
# guard.
#
# Usage: scripts/ci/without-network.sh <command> [args...]
set -euo pipefail

self=$(realpath "$0")

case "${1:-}" in
  --as-root)
    # In the new namespaces, as root: bring loopback up and mask the docker
    # sockets, then run the rest as the caller, unable to gain privileges,
    # with the caller's environment as envfile holds it (sudo reset it),
    # less DOCKER_HOST.
    envfile=$2 uid=$3 gid=$4
    shift 4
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
    exec setpriv --reuid="$uid" --regid="$gid" --init-groups --no-new-privs -- \
      env -i "${vars[@]}" GOPROXY=off GOTOOLCHAIN=local CARGOSHIP_CI_NETNS=1 \
      bash "$self" --as-caller "$@"
    ;;
  --as-caller)
    shift
    root=$(git rev-parse --show-toplevel)
    echo "without-network: checking that the namespace has loopback alone, and no way around it" >&2
    go -C "$root" test -count=1 -v -run '^TestNoNetworkButLoopback$' ./internal/testenv/ >&2
    exec "$@"
    ;;
esac

if [ "$(uname -s)" != Linux ]; then
  echo "without-network: needs Linux (unshare and setpriv); local runs keep testenv's env block and the static guard" >&2
  exit 1
fi
if [ $# -eq 0 ]; then
  echo "usage: scripts/ci/without-network.sh <command> [args...]" >&2
  exit 2
fi

envfile=$(mktemp)
trap 'rm -f "$envfile"' EXIT
env -0 >"$envfile"
sudo unshare --net --mount -- bash "$self" --as-root "$envfile" "$(id -u)" "$(id -g)" "$@"
