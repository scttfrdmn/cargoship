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
# Before the sandbox, outside it and with the network, the script prepares
# what a go command inside needs and can't fetch there (#3249):
#   - the toolchain, resolved by go env GOROOT in the repository's root under
#     the caller's GOTOOLCHAIN, so an automatic switch happens here. It must
#     be the version CI pins (GO_VERSION in .github/workflows/test.yml): the
#     tests and the coverage ratchet depend on the version, so the script
#     refuses any other, older or newer, and prints the version on every
#     run. Inside, that GOROOT's bin is first on PATH, and a command that
#     starts with go runs that go;
#   - the modules, by go mod download in the root module and in the current
#     directory's, which takes test-only modules too.
# Inside, GOPROXY=off and GOTOOLCHAIN=local, so a module or toolchain the
# cache lacks fails at once rather than waiting on a dial. A relative TMPDIR
# is made absolute, so the command and the check, which run from other
# directories, find it.
#
# Linux: a network namespace with loopback alone, a mount namespace of its
# own (whose propagation is private: the host sees none of its mounts), and
# a PID namespace with its own /proc (unshare --pid --fork --mount-proc), so
# no host process is visible: /proc/<pid>/root of the caller's own outer
# process would lead back to the host's files, the hidden sockets among
# them. A network namespace stops packets, not local IPC: a Unix socket
# reached by its path is the same socket in every namespace. So the command
# runs under setpriv --no-new-privs, so sudo and every other setuid program
# can't gain root. /dev/null is bound over each container runtime's socket
# that exists (by stat, so a link to nothing isn't one), since a container
# the daemon starts can have the host's network: rootful docker's
# (/var/run/docker.sock) and podman's (/run/podman/podman.sock); rootless
# docker's and podman's under XDG_RUNTIME_DIR and under /run/user/<uid>; the
# ones a unix:// DOCKER_HOST or CONTAINER_HOST names; every docker context's
# unix endpoint (docker context ls, if docker is installed); and every
# podman connection's (podman system connection list, if podman is). A
# listing that fails, or a path that can't be resolved, gets a warning, not
# silence. DOCKER_HOST and CONTAINER_HOST are unset. Other Unix sockets
# still cross the namespace, D-Bus's system bus among them: the namespace
# doesn't stop a process asking a daemon outside it to act for it.
#   - Under GitHub Actions the namespace is made with sudo: Ubuntu 24.04
#     restricts unprivileged user namespaces.
#   - Elsewhere it tries an unprivileged user namespace first (unshare
#     --user, with util-linux's --map-user to run the command as the
#     caller, not as the namespace's root), then sudo -n.
#   - CARGOSHIP_NETNS_VIA=userns or =sudo takes that way alone (CI checks
#     the unprivileged one).
#   - Each way whose facility is here (a user namespace can be made; sudo
#     -n works) is probed by taking every step of a run with true for the
#     command: the namespaces, ip, mount and setpriv on PATH, loopback up,
#     a bind mount (over a file of the script's own, at least), the
#     privileges dropped. The probe and the run go through one function
#     (linux_enter), so --can-run can't say yes to a way the run can't take.
#   - Exit 3 means this box has no namespace facility at all (no unshare,
#     no unprivileged user namespace, no sudo -n). Any other failure is 1.
#     The pre-commit hook runs without the block only on 3.
#
# macOS: sandbox-exec, with a profile that denies every outbound connection
# but to loopback and to Unix sockets under the temp directory, as tests
# make. It denies port 53 on loopback too, so a resolver listening there (a
# dnsmasq, a VPN client's DNS proxy) can't forward a lookup, on macOS 27 and
# later. On macOS 26 (GitHub's runner, 26.7.3) an allow wins over a deny
# that matches the same connection, in either order, so port 53 on
# loopback stays open there; the script warns on every run (a ::warning::
# under GitHub Actions), and a resolver the system is configured with on
# loopback is still caught, as the check's lookup under .invalid would get
# NXDOMAIN from it. It denies the resolver daemon's socket (mDNSResponder),
# which would look a name up from outside the sandbox, and the docker
# sockets. GODEBUG=netdns=go has Go resolve names itself, so localhost
# still resolves from /etc/hosts, and DOCKER_HOST and CONTAINER_HOST are
# unset. Loopback is the host's own there: a daemon listening on it that
# acts for its client (a local proxy, a docker daemon on tcp://localhost)
# is still reached, and so are mach services, which the profile doesn't
# deny.
#
# Before the command, it proves the sandbox is in effect: internal/testenv's
# TestNoNetworkButLoopback, run inside it with -v, must print "--- PASS:
# TestNoNetworkButLoopback" (a check that didn't run isn't a pass). It must
# see the dial to 192.0.2.1:443 (TEST-NET-1) refused at once ("network is
# unreachable" on Linux, "operation not permitted" on macOS), a lookup of a
# name under .invalid fail because no resolver can be reached, localhost
# resolve and loopback answer; on Linux, sudo -n true fail, each path the
# script hid (CARGOSHIP_NETNS_HIDDEN) be /dev/null, and no host process be
# visible; on macOS, the docker socket, mDNSResponder's and (on 27 and
# later) port 53 on loopback not answer. The script marks the run
# (CARGOSHIP_NETNS_SCRIPT=1), so the check fails, not skips, if the
# sandbox's environment didn't reach it. On a Linux host, CI's control gets
# a timeout and NXDOMAIN instead, sudo succeeds and the socket answers, with
# no real host reached in either. If the sandbox can't be made, or the
# check fails, this fails: it never runs the command with the network, and
# never falls back to running it without.
#
# Usage: scripts/ci/without-network.sh <command> [args...]
#        scripts/ci/without-network.sh --can-run
#          exits 0 if it can make the sandbox here, and names the way; 3 if
#          this box has no namespace facility; 1 otherwise. The pre-commit
#          hook asks, on Linux.
#        scripts/ci/without-network.sh --prepare
#          prepares the toolchain and the modules, as a run does first, and
#          stops; the pre-commit hook runs it before the timed tests.
set -euo pipefail

self=$(realpath "$0")
root=$(cd "$(dirname "$self")/../.." && pwd -P)

refuse() {
  echo "without-network: $*; refusing to run the command with the network" >&2
  exit 1
}

# no_facility refuses with exit 3: this box has no way to make a namespace
# at all, the one case the pre-commit hook may run without the block.
no_facility() {
  echo "without-network: $*; refusing to run the command with the network" >&2
  exit 3
}

# warn says something the caller must see, as a ::warning:: annotation
# under GitHub Actions (on stdout, where the runner reads commands).
warn() {
  if [ "${GITHUB_ACTIONS:-}" = true ]; then
    echo "::warning::without-network: $*"
  else
    echo "without-network: WARNING: $*" >&2
  fi
}

case "${1:-}" in
  --as-root)
    # Linux, in the new namespaces, as root (sudo) or as the user
    # namespace's root (userns): bring loopback up and hide the sockets
    # work/hide names, then run the rest as the caller, unable to gain
    # privileges, with the caller's environment as work/env holds it, less
    # DOCKER_HOST and CONTAINER_HOST. A probe comes this way too, and runs
    # true.
    via=$2 work=$3 uid=$4 gid=$5
    shift 5
    for tool in ip mount setpriv; do
      command -v "$tool" >/dev/null || refuse "$tool isn't on PATH in the namespace"
    done
    ip link set lo up || refuse "can't bring loopback up in the namespace"
    mapfile -d '' -t hide <"$work/hide"
    for path in "${hide[@]}"; do
      mount --bind /dev/null "$path" || refuse "can't hide $path in the namespace"
    done
    if [ "${1:-}" = probe ]; then
      inner=(true)
    else
      mapfile -d '' -t given <"$work/env"
      vars=()
      for kv in "${given[@]}"; do
        case "$kv" in
          DOCKER_HOST=* | CONTAINER_HOST=*) ;;
          *) vars+=("$kv") ;;
        esac
      done
      hidden=$(printf '%s\n' "${hide[@]}")
      inner=(env -i "${vars[@]}" GOPROXY=off GOTOOLCHAIN=local CARGOSHIP_CI_NETNS=1 CARGOSHIP_NETNS_SCRIPT=1 CARGOSHIP_NETNS_HIDDEN="$hidden" bash "$self" --as-caller "$@")
    fi
    case "$via" in
      sudo) exec setpriv --reuid="$uid" --regid="$gid" --init-groups --no-new-privs -- "${inner[@]}" ;;
      userns) exec unshare --user --map-user="$uid" --map-group="$gid" -- setpriv --no-new-privs -- "${inner[@]}" ;;
    esac
    refuse "unknown way $via"
    ;;
  --as-caller)
    # In the sandbox, as the caller: prove the sandbox with the go prepare
    # resolved, then run the command. Only the script's own sandbox starts
    # this step, with its markers set; on its own it would run the command
    # with the network, so it refuses.
    if [ "${CARGOSHIP_NETNS_SCRIPT:-}" != 1 ] || [ "${CARGOSHIP_CI_NETNS:-}" != 1 ]; then
      refuse "--as-caller is the script's own step inside its sandbox; run scripts/ci/without-network.sh <command>"
    fi
    gobin=$2
    shift 2
    echo "without-network: checking that the sandbox has loopback alone, and no way around it" >&2
    if ! check=$("$gobin" -C "$root" test -count=1 -v -run '^TestNoNetworkButLoopback$' ./internal/testenv/ 2>&1); then
      printf '%s\n' "$check" >&2
      refuse "the sandbox check failed"
    fi
    printf '%s\n' "$check" >&2
    grep -q -- '^--- PASS: TestNoNetworkButLoopback ' <<<"$check" ||
      refuse "the sandbox check didn't run: no \"--- PASS: TestNoNetworkButLoopback\" in its output"
    # A child, not an exec: on Linux this step is the PID namespace's init,
    # and stays so for the whole command, so the check in the command's own
    # run (go test ./... takes internal/testenv too) still finds the script
    # at /proc/1, and orphans are reaped.
    rc=0
    "$@" || rc=$?
    exit "$rc"
    ;;
esac

# go_pin prints the Go version CI pins: GO_VERSION in
# .github/workflows/test.yml, which the lanes that run this script use and
# which the other workflows' pins follow.
go_pin() {
  sed -n "s/^  GO_VERSION: '\([0-9][0-9.]*\)'\$/\1/p" "$root/.github/workflows/test.yml"
}

# prepare fills, outside the sandbox and with the network, what a go
# command inside needs and can't fetch there, sets gobin to the go to run
# inside, and puts its directory first on PATH. The toolchain is resolved by
# go env GOROOT in the root under the caller's GOTOOLCHAIN, so an automatic
# switch happens here, and must be CI's pin; the modules are those to build
# and test the root module and the current directory's, test-only ones
# included. On macOS before 27 it warns that port 53 on loopback stays open.
prepare() {
  local goroot mod pin have version
  command -v go >/dev/null || refuse "go isn't on PATH"
  pin=$(go_pin)
  [ -n "$pin" ] || refuse "can't read GO_VERSION, CI's Go pin, from .github/workflows/test.yml"
  goroot=$(cd "$root" && go env GOROOT) || refuse "go env GOROOT failed in $root"
  gobin=$goroot/bin/go
  [ -x "$gobin" ] || refuse "$gobin isn't an executable go"
  have=$(GOTOOLCHAIN=local "$gobin" env GOVERSION) || refuse "$gobin env GOVERSION failed"
  if [ "$have" != "go$pin" ]; then
    refuse "the go here is $have ($gobin), and CI pins go$pin (GO_VERSION in .github/workflows/test.yml). The tests and the coverage ratchet depend on the version, so a run on any other isn't CI's. Install go$pin, or run with GOTOOLCHAIN=go$pin, which has go fetch it"
  fi
  echo "without-network: $have, CI's pin, at $gobin" >&2
  (cd "$root" && GOTOOLCHAIN=local "$gobin" mod download) || refuse "go mod download failed in $root"
  mod=$(GOTOOLCHAIN=local "$gobin" env GOMOD) || refuse "go env GOMOD failed in $PWD"
  case "$mod" in
    "" | /dev/null | "$root/go.mod") ;;
    *) GOTOOLCHAIN=local "$gobin" mod download || refuse "go mod download failed in ${mod%/go.mod}" ;;
  esac
  PATH=$goroot/bin:$PATH
  export PATH
  if [ "$(uname -s)" = Darwin ]; then
    version=$(sw_vers -productVersion 2>/dev/null) || version=
    if [ "${version%%.*}" -lt 27 ] 2>/dev/null; then
      warn "on macOS $version the sandbox can't deny port 53 on loopback (an allow wins over a deny there): a resolver listening on loopback but not configured as the system's can still forward a lookup (#3249)"
    fi
  fi
}

# linux_hide writes to out, NUL-separated and resolved, the paths the
# namespace hides under /dev/null: probe, a file of the script's own, which
# proves the bind mounts work where no socket exists, and each container
# runtime's socket that exists.
linux_hide() {
  local probe=$1 out=$2 dir var line list sock real
  local socks=(/var/run/docker.sock /run/podman/podman.sock)
  local dirs=("/run/user/$(id -u)")
  declare -A seen=()
  if [ -n "${XDG_RUNTIME_DIR:-}" ]; then
    dirs+=("$XDG_RUNTIME_DIR")
  fi
  for dir in "${dirs[@]}"; do
    socks+=("$dir/docker.sock" "$dir/podman/podman.sock")
  done
  for var in DOCKER_HOST CONTAINER_HOST; do
    case "${!var:-}" in
      unix://*) socks+=("${!var#unix://}") ;;
    esac
  done
  if command -v docker >/dev/null; then
    if list=$(timeout 10 docker context ls --format '{{.DockerEndpoint}}' 2>&1); then
      while IFS= read -r line; do
        case "$line" in
          unix://*) socks+=("${line#unix://}") ;;
        esac
      done <<<"$list"
    else
      warn "docker context ls failed, so no docker context's socket is hidden but the ones named above: $list"
    fi
  fi
  if command -v podman >/dev/null; then
    if list=$(timeout 10 podman system connection list --format '{{.URI}}' 2>&1); then
      while IFS= read -r line; do
        case "$line" in
          unix://*) socks+=("${line#unix://}") ;;
        esac
      done <<<"$list"
    else
      warn "podman system connection list failed, so no podman connection's socket is hidden but the ones named above: $list"
    fi
  fi
  printf '%s\0' "$probe" >"$out"
  for sock in "${socks[@]}"; do
    # test -e, a stat: a link to nothing (podman-docker's docker.sock while
    # podman's socket is off) isn't a socket.
    [ -e "$sock" ] || continue
    if ! real=$(realpath -e -- "$sock" 2>&1); then
      warn "can't resolve $sock ($real), so it's hidden by that path alone"
      real=$sock
    fi
    [ -z "${seen[$real]:-}" ] || continue
    seen[$real]=1
    printf '%s\0' "$real" >>"$out"
  done
}

# linux_enter makes the namespaces by way $1 and runs this script's
# --as-root step in them, with work's lists, then the rest as the caller:
# probe, which runs true, or the go to run and the command. The new PID
# namespace's init is that step (--fork), with a /proc of its own
# (--mount-proc), and dies with unshare (--kill-child). --can-run's probe
# and the run both come through here, with the same steps, so they can't
# disagree.
linux_enter() {
  local way=$1
  shift
  local ns=(--net --mount --pid --fork --kill-child --mount-proc)
  case "$way" in
    sudo) sudo -n unshare "${ns[@]}" -- bash "$self" --as-root sudo "$work" "$(id -u)" "$(id -g)" "$@" ;;
    userns) unshare --user --map-root-user "${ns[@]}" -- bash "$self" --as-root userns "$work" "$(id -u)" "$(id -g)" "$@" ;;
    *) refuse "unknown way $way" ;;
  esac
}

# linux_way names the first way whose probe works here: the one
# CARGOSHIP_NETNS_VIA names alone; under GitHub Actions, sudo; elsewhere an
# unprivileged user namespace, then sudo. Only a way whose facility is here
# is probed. With no facility at all it exits 3; if each way with one fails
# its probe, it refuses, with each probe's error.
linux_way() {
  local ways=() have=() way
  case "${CARGOSHIP_NETNS_VIA:-}" in
    userns | sudo) ways=("$CARGOSHIP_NETNS_VIA") ;;
    "")
      if [ "${GITHUB_ACTIONS:-}" = true ]; then
        ways=(sudo)
      else
        ways=(userns sudo)
      fi
      ;;
    *) refuse "CARGOSHIP_NETNS_VIA is ${CARGOSHIP_NETNS_VIA}, want userns or sudo" ;;
  esac
  command -v unshare >/dev/null || no_facility "this box has no namespace facility: unshare isn't on PATH"
  for way in "${ways[@]}"; do
    case "$way" in
      userns)
        if unshare --user --map-root-user -- true </dev/null 2>"$work/facility-userns.err"; then
          have+=(userns)
        fi
        ;;
      sudo)
        if sudo -n true </dev/null 2>"$work/facility-sudo.err"; then
          have+=(sudo)
        fi
        ;;
    esac
  done
  if [ ${#have[@]} -eq 0 ]; then
    for way in "${ways[@]}"; do
      echo "without-network: no $way here: $(tr '\n' ' ' <"$work/facility-$way.err")" >&2
    done
    no_facility "this box has no namespace facility (${ways[*]} tried)"
  fi
  for way in "${have[@]}"; do
    if linux_enter "$way" probe </dev/null 2>"$work/probe-$way.err"; then
      echo "$way"
      return
    fi
  done
  for way in "${have[@]}"; do
    echo "without-network: the $way way failed: $(tr '\n' ' ' <"$work/probe-$way.err")" >&2
  done
  refuse "this box can make a namespace (${have[*]}), but not one with loopback up, the sockets hidden and the privileges dropped"
}

# darwin_profile is the sandbox-exec profile: no outbound connection but to
# loopback, less port 53 (macOS 27 and later, where the last rule that
# matches wins), and to Unix sockets under tmp. A sandbox strips the setuid
# and setgid bits from a chmod unless file-write-setugid is allowed, which
# the tests of the manifest's mode bits need; a set-user-ID file of the
# caller's own gains nothing over the caller.
darwin_profile() {
  local tmp=$1
  cat <<EOF
(version 1)
(allow default)
(allow file-write-setugid)
(deny network-outbound)
(allow network-outbound (remote ip "localhost:*"))
(deny network-outbound (remote ip "localhost:53"))
(allow network-outbound (remote unix-socket (subpath "$tmp")))
(deny network-outbound (remote unix-socket (path-literal "/private/var/run/mDNSResponder")))
EOF
}

mode=run
case "${1:-}" in
  --can-run | --prepare) mode=$1 ;;
  "")
    echo "usage: scripts/ci/without-network.sh <command> [args...] | --can-run | --prepare" >&2
    exit 2
    ;;
esac
case "${TMPDIR:-}" in
  "" | /*) ;;
  *)
    TMPDIR=$(cd "$TMPDIR" && pwd) || refuse "TMPDIR $TMPDIR isn't a directory"
    export TMPDIR
    ;;
esac
if [ "$mode" = --prepare ]; then
  prepare
  exit 0
fi

os=$(uname -s)
case "$os" in
  Linux)
    work=$(cd "$(mktemp -d)" && pwd -P)
    trap 'rm -rf "$work"' EXIT
    : >"$work/probe"
    linux_hide "$work/probe" "$work/hide"
    if [ "$mode" = --can-run ]; then
      way=$(linux_way)
      echo "without-network: can run here, by $way"
      exit 0
    fi
    prepare
    if [ "$1" = go ]; then
      set -- "$gobin" "${@:2}"
    fi
    env -0 >"$work/env"
    way=$(linux_way)
    linux_enter "$way" "$gobin" "$@"
    ;;
  Darwin)
    command -v sandbox-exec >/dev/null || refuse "sandbox-exec isn't on PATH"
    tmp=$(cd "${TMPDIR:-/tmp}" && pwd -P)
    case "$tmp" in
      *'"'* | *\\*) refuse "the temp directory $tmp has a quote or backslash the profile can't hold" ;;
    esac
    sandbox=(sandbox-exec -p "$(darwin_profile "$tmp")")
    if [ "$mode" = --can-run ]; then
      "${sandbox[@]}" /usr/bin/true || refuse "sandbox-exec refused its profile"
      echo "without-network: can run here, by sandbox-exec"
      exit 0
    fi
    prepare
    if [ "$1" = go ]; then
      set -- "$gobin" "${@:2}"
    fi
    exec "${sandbox[@]}" \
      env -u DOCKER_HOST -u CONTAINER_HOST GOPROXY=off GOTOOLCHAIN=local GODEBUG="${GODEBUG:+$GODEBUG,}netdns=go" \
      CARGOSHIP_CI_NETNS=1 CARGOSHIP_NETNS_SCRIPT=1 \
      bash "$self" --as-caller "$gobin" "$@"
    ;;
  *) refuse "no sandbox for $os" ;;
esac
