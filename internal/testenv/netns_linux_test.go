//go:build linux

package testenv

import (
	"context"
	"errors"
	"net"
	"os"
	"os/exec"
	"syscall"
	"testing"
	"time"
)

// netnsProbeName is a name under .invalid (RFC 6761), which no resolver
// answers but with NXDOMAIN. The trailing dot keeps the search list off it.
const netnsProbeName = "netns-check.invalid."

// dockerSocket is where the docker daemon listens on GitHub's runners. A
// Unix socket reached by its path crosses network namespaces, and a
// container the daemon starts can have the host's network.
const dockerSocket = "/var/run/docker.sock"

// TestNoNetworkButLoopback tells CI's network namespace with loopback alone,
// the OS-level backstop to the network block (#3235), from the host
// (#3249). It touches no real host in either: 192.0.2.1 is TEST-NET-1, which
// never routes, and a name under .invalid has no answer but NXDOMAIN.
//
//   - CARGOSHIP_CI_NETNS=1, which scripts/ci/without-network.sh sets inside
//     the namespace: the dial to 192.0.2.1:443 fails at once with "network is
//     unreachable", and the lookup fails because the resolver can't be
//     reached, not with NXDOMAIN.
//   - CARGOSHIP_CI_NETNS=outside, CI's control on the host: the dial times
//     out and the lookup gets NXDOMAIN from the runner's resolver.
//
// In both, loopback answers. The two runs differ in exactly that way, so a
// pass inside means the namespace is in effect.
//
// Nor is there a way around the namespace through root or the container
// runtime: inside, sudo -n true fails (setpriv --no-new-privs), the docker
// socket can't be reached (/dev/null is bound over it, in the namespace's
// own mounts) and DOCKER_HOST is unset; on the host, as the control shows,
// sudo -n true succeeds and the socket answers. Unset, the test skips.
func TestNoNetworkButLoopback(t *testing.T) {
	var inside bool
	switch os.Getenv("CARGOSHIP_CI_NETNS") {
	case "1":
		inside = true
	case "outside":
	default:
		t.Skip("CARGOSHIP_CI_NETNS isn't set: not scripts/ci/without-network.sh's namespace or CI's control")
	}

	d := net.Dialer{Timeout: 5 * time.Second}
	c, err := d.Dial("tcp", "192.0.2.1:443")
	if err == nil {
		_ = c.Close()
		t.Fatal("dialed 192.0.2.1:443, a TEST-NET-1 address that never routes")
	}
	var netErr net.Error
	timedOut := errors.As(err, &netErr) && netErr.Timeout()
	switch {
	case inside && !errors.Is(err, syscall.ENETUNREACH):
		t.Errorf("dial 192.0.2.1:443: %v; want network is unreachable, as in a namespace with loopback alone", err)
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
		t.Errorf("look up %s: %v; a resolver answered NXDOMAIN, want its dial to fail, as in a namespace with loopback alone", netnsProbeName, err)
	case !inside && !dnsErr.IsNotFound:
		t.Errorf("look up %s: %v; want NXDOMAIN from the host's resolver", netnsProbeName, err)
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

	sudoCtx, sudoCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer sudoCancel()
	out, sudoErr := exec.CommandContext(sudoCtx, "sudo", "-n", "true").CombinedOutput()
	switch {
	case inside && sudoErr == nil:
		t.Error("sudo -n true succeeded; want it refused, as under setpriv --no-new-privs")
	case !inside && sudoErr != nil:
		t.Errorf("sudo -n true: %v: %s; want it to succeed on the host, as on GitHub's runners", sudoErr, out)
	}

	dc, dockerErr := d.Dial("unix", dockerSocket)
	if dockerErr == nil {
		_ = dc.Close()
	}
	switch {
	case inside && dockerErr == nil:
		t.Errorf("connected to %s; want it unreachable, with /dev/null bound over it", dockerSocket)
	case !inside && dockerErr != nil:
		t.Errorf("connect to %s: %v; want it to answer on the host, as on GitHub's runners", dockerSocket, dockerErr)
	}
	if _, ok := os.LookupEnv("DOCKER_HOST"); inside && ok {
		t.Error("DOCKER_HOST is set; want it unset in the namespace")
	}
}
