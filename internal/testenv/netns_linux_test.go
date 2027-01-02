//go:build linux

package testenv

import (
	"context"
	"errors"
	"net"
	"os"
	"syscall"
	"testing"
	"time"
)

// TestNoNetworkButLoopback proves a CI lane runs in a network namespace with
// loopback alone, the OS-level backstop to the network block (#3235): a dial
// to 192.0.2.1:443 (TEST-NET-1) fails with "network is unreachable", a public
// name doesn't resolve and can't be dialed, and loopback answers. It runs
// where scripts/ci/without-network.sh sets CARGOSHIP_CI_NETNS=1, first, inside
// the namespace, and fails anywhere else that sets it: CI runs it once outside
// the namespace too, and requires that to fail.
func TestNoNetworkButLoopback(t *testing.T) {
	if os.Getenv("CARGOSHIP_CI_NETNS") != "1" {
		t.Skip("not in scripts/ci/without-network.sh's network namespace")
	}
	d := net.Dialer{Timeout: 5 * time.Second}
	if c, err := d.Dial("tcp", "192.0.2.1:443"); err == nil {
		_ = c.Close()
		t.Error("dialed 192.0.2.1:443; want network is unreachable")
	} else if !errors.Is(err, syscall.ENETUNREACH) {
		t.Errorf("dial 192.0.2.1:443: %v; want network is unreachable", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var dnsErr *net.DNSError
	if addrs, err := net.DefaultResolver.LookupHost(ctx, "example.com"); err == nil {
		t.Errorf("example.com resolved to %v; want a failed lookup", addrs)
	} else if !errors.As(err, &dnsErr) {
		t.Errorf("look up example.com: %v; want a DNS failure", err)
	}
	if c, err := d.DialContext(ctx, "tcp", "example.com:443"); err == nil {
		_ = c.Close()
		t.Error("dialed example.com:443; want a DNS failure or network is unreachable")
	} else if !errors.As(err, &dnsErr) && !errors.Is(err, syscall.ENETUNREACH) {
		t.Errorf("dial example.com:443: %v; want a DNS failure or network is unreachable", err)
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
	c, err := d.Dial("tcp", l.Addr().String())
	if err != nil {
		t.Fatalf("dial loopback %s: %v; the namespace's loopback isn't up", l.Addr(), err)
	}
	_ = c.Close()
}
