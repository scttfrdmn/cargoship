//go:build linux || darwin

package testenv

import (
	"context"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// netnsProbeName is a name under .invalid (RFC 6761), which no resolver
// answers but with NXDOMAIN. The trailing dot keeps the search list off it.
const netnsProbeName = "netns-check.invalid."

// dockerSocket is where the docker daemon listens on GitHub's runners, and
// where Docker Desktop and OrbStack link their sockets on macOS. A Unix
// socket reached by its path crosses network namespaces, and a container
// the daemon starts can have the host's network.
const dockerSocket = "/var/run/docker.sock"

// mDNSResponderSocket is macOS's resolver daemon. A lookup through it
// leaves the machine from outside the sandbox, whatever the sandbox denies
// the process that asks.
const mDNSResponderSocket = "/private/var/run/mDNSResponder"

// podmanSocket is rootful podman's API socket. Podman, like docker, can
// start a container with the host's network.
const podmanSocket = "/run/podman/podman.sock"

// TestNoNetworkButLoopback tells scripts/ci/without-network.sh's sandbox, the
// OS-level backstop to the network block (#3235), from the host (#3249). On
// Linux the sandbox is a network namespace with loopback alone; on macOS it
// is sandbox-exec with a profile that denies every outbound connection but
// to loopback and to Unix sockets under the temp directory. It touches no
// real host in either: 192.0.2.1 is TEST-NET-1, which never routes, and a
// name under .invalid has no answer but NXDOMAIN.
//
//   - CARGOSHIP_CI_NETNS=1, which the script sets inside the sandbox: the
//     dial to 192.0.2.1:443 fails at once, with "network is unreachable" on
//     Linux and "operation not permitted" on macOS, and the lookup fails
//     because no resolver can be reached, not with NXDOMAIN.
//   - CARGOSHIP_CI_NETNS=outside, CI's control on a Linux host: the dial
//     times out and the lookup gets NXDOMAIN from the runner's resolver.
//
// In both, loopback answers and localhost resolves (from /etc/hosts; on
// macOS the script sets GODEBUG=netdns=go, as the resolver daemon is
// denied). The two runs differ in exactly that way, so a pass inside means
// the sandbox is in effect.
//
// Nor is there a way around it through root, a container runtime or a
// resolver daemon. On Linux, inside, sudo -n true fails (setpriv
// --no-new-privs), the docker socket can't be reached (/dev/null is bound
// over it, in the namespace's own mounts) and DOCKER_HOST is unset; on the
// host, as the control shows, sudo -n true succeeds and the socket answers.
// Each container runtime's socket that exists, and each path the script
// says it hid, is /dev/null inside (checkHidden). On macOS, inside, the
// docker socket and mDNSResponder's can't be reached, nor, on macOS 27 and
// later, can port 53 on loopback, where a local resolver would forward a
// lookup; DOCKER_HOST is unset, while a Unix socket under the temp
// directory, as a test makes, still answers. Unset, the test skips.
func TestNoNetworkButLoopback(t *testing.T) {
	var inside bool
	switch os.Getenv("CARGOSHIP_CI_NETNS") {
	case "1":
		inside = true
	case "outside":
	default:
		t.Skip("CARGOSHIP_CI_NETNS isn't set: not scripts/ci/without-network.sh's sandbox or CI's control")
	}

	d := net.Dialer{Timeout: 5 * time.Second}
	c, err := d.Dial("tcp", "192.0.2.1:443")
	if err == nil {
		_ = c.Close()
		t.Fatal("dialed 192.0.2.1:443, a TEST-NET-1 address that never routes")
	}
	refused, refusal := syscall.ENETUNREACH, "network is unreachable, as in a namespace with loopback alone"
	if runtime.GOOS == "darwin" {
		refused, refusal = syscall.EPERM, "operation not permitted, as under the sandbox's profile"
	}
	var netErr net.Error
	timedOut := errors.As(err, &netErr) && netErr.Timeout()
	switch {
	case inside && !errors.Is(err, refused):
		t.Errorf("dial 192.0.2.1:443: %v; want %s", err, refusal)
	case !inside && !timedOut:
		t.Errorf("dial 192.0.2.1:443: %v; want a timeout, as on a host whose packets leave it and reach nothing", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var dnsErr *net.DNSError
	addrs, err := net.DefaultResolver.LookupHost(ctx, netnsProbeName)
	switch {
	case err == nil:
		t.Errorf("%s resolved to %v; want no answer", netnsProbeName, addrs)
	case !errors.As(err, &dnsErr):
		t.Errorf("look up %s: %v; want a DNS error", netnsProbeName, err)
	case inside && dnsErr.IsNotFound:
		t.Errorf("look up %s: %v; a resolver answered NXDOMAIN, want no resolver reachable", netnsProbeName, err)
	case !inside && !dnsErr.IsNotFound:
		t.Errorf("look up %s: %v; want NXDOMAIN from the host's resolver", netnsProbeName, err)
	}
	if addrs, err := net.DefaultResolver.LookupHost(ctx, "localhost"); err != nil || !slices.Contains(addrs, "127.0.0.1") {
		t.Errorf("look up localhost: %v, %v; want 127.0.0.1 among its addresses", addrs, err)
	}

	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen on loopback: %v", err)
	}
	defer func() { _ = l.Close() }()
	go func() {
		if c, err := l.Accept(); err == nil {
			_ = c.Close()
		}
	}()
	c, err = d.Dial("tcp", l.Addr().String())
	if err != nil {
		t.Fatalf("dial loopback %s: %v; loopback isn't up", l.Addr(), err)
	}
	_ = c.Close()

	if runtime.GOOS == "linux" {
		sudoCtx, sudoCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer sudoCancel()
		out, sudoErr := exec.CommandContext(sudoCtx, "sudo", "-n", "true").CombinedOutput()
		switch {
		case inside && sudoErr == nil:
			t.Error("sudo -n true succeeded; want it refused, as under setpriv --no-new-privs")
		case !inside && sudoErr != nil:
			t.Errorf("sudo -n true: %v: %s; want it to succeed on the host, as on GitHub's runners", sudoErr, out)
		}
	}

	sockets := []string{dockerSocket}
	if runtime.GOOS == "darwin" {
		sockets = append(sockets, mDNSResponderSocket)
	}
	for _, sock := range sockets {
		sc, sockErr := d.Dial("unix", sock)
		if sockErr == nil {
			_ = sc.Close()
		}
		switch {
		case inside && sockErr == nil:
			t.Errorf("connected to %s; want it unreachable in the sandbox", sock)
		case !inside && sockErr != nil:
			t.Errorf("connect to %s: %v; want it to answer on the host, as on GitHub's runners", sock, sockErr)
		}
	}
	if _, ok := os.LookupEnv("DOCKER_HOST"); inside && ok {
		t.Error("DOCKER_HOST is set; want it unset in the sandbox")
	}
	if inside && runtime.GOOS == "linux" {
		checkHidden(t)
	}
	if inside && runtime.GOOS == "darwin" && macOSMajor(t) < 27 {
		t.Log("port 53 on loopback isn't checked: on macOS 26 the sandbox's loopback allow wins over its deny of port 53 (#3249); the lookup above still fails if the system's resolver is on loopback")
	} else if inside && runtime.GOOS == "darwin" {
		for _, addr := range []string{"127.0.0.1:53", "[::1]:53"} {
			for _, network := range []string{"tcp", "udp"} {
				dc, dnsErr := d.Dial(network, addr)
				if dnsErr == nil {
					_ = dc.Close()
				}
				if !errors.Is(dnsErr, syscall.EPERM) {
					t.Errorf("dial %s %s: %v; want operation not permitted, so no resolver on loopback can forward a lookup", network, addr, dnsErr)
				}
			}
		}
	}
	if runtime.GOOS == "darwin" {
		checkTempSocket(t)
	}
}

// macOSMajor returns the running macOS's major version (26 for 26.7.3),
// from sw_vers.
func macOSMajor(t *testing.T) int {
	t.Helper()
	out, err := exec.Command("sw_vers", "-productVersion").Output()
	if err != nil {
		t.Fatalf("sw_vers -productVersion: %v", err)
	}
	v := strings.TrimSpace(string(out))
	major, err := strconv.Atoi(strings.SplitN(v, ".", 2)[0])
	if err != nil {
		t.Fatalf("macOS version %q: %v", v, err)
	}
	return major
}

// containerSockets are where the sockets of container runtimes that can
// start a container with the host's network are, on Linux: rootful
// docker's and podman's, and rootless docker's and podman's under
// XDG_RUNTIME_DIR.
func containerSockets() []string {
	socks := []string{dockerSocket, podmanSocket}
	if dir := os.Getenv("XDG_RUNTIME_DIR"); dir != "" {
		socks = append(socks, filepath.Join(dir, "docker.sock"), filepath.Join(dir, "podman", "podman.sock"))
	}
	return socks
}

// checkHidden fails t unless each of these is /dev/null, bound over it in
// the namespace's own mounts: every container runtime socket that exists
// here (containerSockets); every path the script says it hid
// (CARGOSHIP_NETNS_HIDDEN, one per line, the current docker context's
// endpoint and the script's own probe file among them); and every path a
// CI step expects hidden (CARGOSHIP_NETNS_EXPECT_HIDDEN, one per line),
// which must exist.
func checkHidden(t *testing.T) {
	t.Helper()
	devNull, err := os.Stat(os.DevNull)
	if err != nil {
		t.Fatalf("stat %s: %v", os.DevNull, err)
	}
	var paths []string
	for _, p := range containerSockets() {
		if _, err := os.Lstat(p); err == nil {
			paths = append(paths, p)
		}
	}
	paths = append(paths, pathLines(os.Getenv("CARGOSHIP_NETNS_HIDDEN"))...)
	paths = append(paths, pathLines(os.Getenv("CARGOSHIP_NETNS_EXPECT_HIDDEN"))...)
	for _, p := range paths {
		fi, err := os.Stat(p)
		switch {
		case err != nil:
			t.Errorf("stat %s: %v; want %s bound over it", p, err, os.DevNull)
		case !os.SameFile(fi, devNull):
			t.Errorf("%s is a %v, not %s: the namespace didn't hide it", p, fi.Mode().Type(), os.DevNull)
		default:
			t.Logf("hidden: %s", p)
		}
	}
}

// pathLines splits s, one path per line, and drops empty lines.
func pathLines(s string) []string {
	return strings.FieldsFunc(s, func(r rune) bool { return r == '\n' })
}

// checkTempSocket fails t unless a Unix socket under the temp directory, as
// a test makes one, answers: the sandbox's profile allows those.
func checkTempSocket(t *testing.T) {
	t.Helper()
	// A short name: a socket's path has a limit of about 100 bytes.
	sock := filepath.Join(os.TempDir(), "netns-"+strconv.Itoa(os.Getpid())+".sock")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatalf("listen on %s: %v", sock, err)
	}
	defer func() { _ = l.Close(); _ = os.Remove(sock) }()
	go func() {
		if c, err := l.Accept(); err == nil {
			_ = c.Close()
		}
	}()
	c, err := net.Dial("unix", sock)
	if err != nil {
		t.Fatalf("connect to %s: %v; want a Unix socket under the temp directory to answer", sock, err)
	}
	_ = c.Close()
}
