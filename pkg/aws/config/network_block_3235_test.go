package config

import (
	"context"
	"errors"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/scttfrdmn/cargoship/internal/testenv"
)

// TestBuildTransportMeetsTheNetworkBlock pins #3235 for the transport
// cargoship builds for S3: it takes its proxy from the environment, so under
// testenv.Isolate, which this test binary runs from init, and with no
// real-AWS opt-in, a request it sends to a host outside loopback is refused
// at the dead loopback proxy before it leaves the machine. A transport with no
// Proxy would send it straight out, past the block. The request goes to
// 192.0.2.1 (TEST-NET-1, which never routes), so even without the block it
// reaches no host.
func TestBuildTransportMeetsTheNetworkBlock(t *testing.T) {
	if testenv.RealAWS() {
		t.Skip("real-AWS opt-in set: the network block is off")
	}
	client := &http.Client{Transport: DefaultHTTPTransportConfig().BuildTransport(), Timeout: 10 * time.Second}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://192.0.2.1/", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.Do(req)
	if err == nil {
		_ = resp.Body.Close()
		t.Fatal("a GET to 192.0.2.1 through BuildTransport's transport succeeded; want it refused by the dead proxy")
	}
	var op *net.OpError
	if !errors.As(err, &op) || op.Op != "proxyconnect" || !strings.Contains(err.Error(), "127.0.0.1:9") {
		t.Fatalf("a GET to 192.0.2.1 through BuildTransport's transport failed with %v; "+
			"want a proxyconnect error from the dead proxy at 127.0.0.1:9", err)
	}
}
