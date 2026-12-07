package config

import (
	"crypto/tls"
	"testing"
	"time"
)

func TestDefaultHTTPTransportConfig(t *testing.T) {
	cfg := DefaultHTTPTransportConfig()

	if !cfg.EnableHTTP2 {
		t.Error("Expected HTTP/2 enabled by default")
	}
	if cfg.MaxIdleConnsPerHost != 100 {
		t.Errorf("Expected 100 max idle conns, got %d", cfg.MaxIdleConnsPerHost)
	}
	if cfg.MaxConnsPerHost != 100 {
		t.Errorf("Expected 100 max conns, got %d", cfg.MaxConnsPerHost)
	}
	if cfg.IdleConnTimeout != 300*time.Second {
		t.Errorf("Expected 300s timeout, got %v", cfg.IdleConnTimeout)
	}
	if cfg.TCPKeepAlive != 30*time.Second {
		t.Errorf("Expected 30s keep-alive, got %v", cfg.TCPKeepAlive)
	}
	if cfg.TLSMinVersion != tls.VersionTLS12 {
		t.Errorf("Expected TLS 1.2, got %d", cfg.TLSMinVersion)
	}
}

func TestAggressiveHTTPTransportConfig(t *testing.T) {
	cfg := AggressiveHTTPTransportConfig()

	if !cfg.EnableHTTP2 {
		t.Error("Expected HTTP/2 enabled for aggressive profile")
	}
	if cfg.MaxIdleConnsPerHost != 200 {
		t.Errorf("Expected 200 max idle conns for aggressive, got %d", cfg.MaxIdleConnsPerHost)
	}
	if cfg.MaxConnsPerHost != 200 {
		t.Errorf("Expected 200 max conns for aggressive, got %d", cfg.MaxConnsPerHost)
	}
}

func TestConservativeHTTPTransportConfig(t *testing.T) {
	cfg := ConservativeHTTPTransportConfig()

	if !cfg.EnableHTTP2 {
		t.Error("Expected HTTP/2 enabled for conservative profile")
	}
	if cfg.MaxIdleConnsPerHost != 50 {
		t.Errorf("Expected 50 max idle conns for conservative, got %d", cfg.MaxIdleConnsPerHost)
	}
	if cfg.MaxConnsPerHost != 50 {
		t.Errorf("Expected 50 max conns for conservative, got %d", cfg.MaxConnsPerHost)
	}
}

func TestBuildTransport(t *testing.T) {
	cfg := DefaultHTTPTransportConfig()
	transport := cfg.BuildTransport()

	if transport.MaxIdleConnsPerHost != 100 {
		t.Errorf("Expected 100 max idle conns, got %d", transport.MaxIdleConnsPerHost)
	}
	if transport.MaxConnsPerHost != 100 {
		t.Errorf("Expected 100 max conns per host, got %d", transport.MaxConnsPerHost)
	}
	// Issue #34 Phase 2.3: Increased from 200 to 1024 for better connection reuse
	if transport.MaxIdleConns != 1024 {
		t.Errorf("Expected 1024 max idle conns, got %d", transport.MaxIdleConns)
	}
	if !transport.ForceAttemptHTTP2 {
		t.Error("Expected ForceAttemptHTTP2 enabled")
	}
	if !transport.DisableCompression {
		t.Error("Expected compression disabled")
	}
	if transport.IdleConnTimeout != 300*time.Second {
		t.Errorf("Expected 300s idle timeout, got %v", transport.IdleConnTimeout)
	}
	if transport.TLSHandshakeTimeout != 10*time.Second {
		t.Errorf("Expected 10s TLS timeout, got %v", transport.TLSHandshakeTimeout)
	}
	if transport.ExpectContinueTimeout != 1*time.Second {
		t.Errorf("Expected 1s expect continue timeout, got %v", transport.ExpectContinueTimeout)
	}
	if transport.ResponseHeaderTimeout != 30*time.Second {
		t.Errorf("Expected 30s response header timeout, got %v", transport.ResponseHeaderTimeout)
	}
	if transport.TLSClientConfig.MinVersion != tls.VersionTLS12 {
		t.Errorf("Expected TLS 1.2, got %d", transport.TLSClientConfig.MinVersion)
	}
	if len(transport.TLSClientConfig.NextProtos) != 2 {
		t.Errorf("Expected 2 NextProtos, got %d", len(transport.TLSClientConfig.NextProtos))
	}
	if transport.TLSClientConfig.NextProtos[0] != "h2" {
		t.Errorf("Expected first NextProto to be h2, got %s", transport.TLSClientConfig.NextProtos[0])
	}
}

func TestBuildTransportWithHTTP2Disabled(t *testing.T) {
	cfg := DefaultHTTPTransportConfig()
	cfg.EnableHTTP2 = false
	transport := cfg.BuildTransport()

	if transport.ForceAttemptHTTP2 {
		t.Error("Expected ForceAttemptHTTP2 disabled when HTTP/2 is disabled")
	}
}

func TestNetworkProfiles(t *testing.T) {
	tests := []struct {
		name         string
		config       *HTTPTransportConfig
		maxIdleConns int
	}{
		{name: "default", config: DefaultHTTPTransportConfig(), maxIdleConns: 100},
		{name: "aggressive", config: AggressiveHTTPTransportConfig(), maxIdleConns: 200},
		{name: "conservative", config: ConservativeHTTPTransportConfig(), maxIdleConns: 50},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.config.MaxIdleConnsPerHost != tt.maxIdleConns {
				t.Errorf("Expected %d max idle conns, got %d", tt.maxIdleConns, tt.config.MaxIdleConnsPerHost)
			}
		})
	}
}

func TestHTTPTransportConfigCustomization(t *testing.T) {
	cfg := DefaultHTTPTransportConfig()

	// Modify configuration
	cfg.MaxIdleConnsPerHost = 150
	cfg.IdleConnTimeout = 600 * time.Second

	// Verify modifications
	if cfg.MaxIdleConnsPerHost != 150 {
		t.Errorf("Expected 150 max idle conns after modification, got %d", cfg.MaxIdleConnsPerHost)
	}
	if cfg.IdleConnTimeout != 600*time.Second {
		t.Errorf("Expected 600s idle timeout after modification, got %v", cfg.IdleConnTimeout)
	}

	// Build transport and verify changes propagate
	transport := cfg.BuildTransport()
	if transport.MaxIdleConnsPerHost != 150 {
		t.Errorf("Expected transport to have 150 max idle conns, got %d", transport.MaxIdleConnsPerHost)
	}
	if transport.IdleConnTimeout != 600*time.Second {
		t.Errorf("Expected transport to have 600s idle timeout, got %v", transport.IdleConnTimeout)
	}
}

func BenchmarkBuildTransport(b *testing.B) {
	cfg := DefaultHTTPTransportConfig()
	b.ResetTimer()

	for i := 0; i < b.N; i++ {
		_ = cfg.BuildTransport()
	}
}

func BenchmarkDefaultHTTPTransportConfig(b *testing.B) {
	b.ResetTimer()

	for i := 0; i < b.N; i++ {
		_ = DefaultHTTPTransportConfig()
	}
}

// x/net v0.59.0 deprecated http2.ConfigureTransport in favour of
// http.Transport.Protocols, so the enabling mechanism changed. The old call
// installed an HTTP/2 implementation as a side effect and left nothing on the
// transport to assert; the field is observable, so it is now checked directly —
// HTTP/2 to S3 is a throughput property, and silently losing it would not fail
// any other test.
func TestBuildTransportProtocols(t *testing.T) {
	t.Run("HTTP/2 enabled advertises h2 and keeps an HTTP/1.1 fallback", func(t *testing.T) {
		cfg := DefaultHTTPTransportConfig()
		cfg.EnableHTTP2 = true
		tr := cfg.BuildTransport()

		if tr.Protocols == nil {
			t.Fatal("Transport.Protocols must be set when EnableHTTP2 is true")
		}
		if !tr.Protocols.HTTP2() {
			t.Error("HTTP/2 must be enabled")
		}
		// Without HTTP/1.1 a proxy or endpoint that cannot negotiate h2 fails
		// outright rather than falling back.
		if !tr.Protocols.HTTP1() {
			t.Error("HTTP/1.1 must stay enabled as a fallback")
		}
		// ALPN still has to offer both, which is a separate mechanism from Protocols.
		want := []string{"h2", "http/1.1"}
		if got := tr.TLSClientConfig.NextProtos; len(got) != 2 || got[0] != want[0] || got[1] != want[1] {
			t.Errorf("NextProtos = %v, want %v", got, want)
		}
	})

	t.Run("HTTP/2 disabled leaves Protocols unset", func(t *testing.T) {
		cfg := DefaultHTTPTransportConfig()
		cfg.EnableHTTP2 = false
		tr := cfg.BuildTransport()
		if tr.Protocols != nil {
			t.Errorf("Protocols = %v, want nil when EnableHTTP2 is false", tr.Protocols)
		}
	})
}
