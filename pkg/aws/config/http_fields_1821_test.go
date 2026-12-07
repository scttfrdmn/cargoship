package config

import (
	"crypto/tls"
	"net"
	"reflect"
	"testing"
	"time"
)

// TestHTTPTransportConfig_EveryFieldIsApplied pins #1821: each field of
// HTTPTransportConfig reaches the transport BuildTransport builds, or its
// dialer. MaxConcurrentStreams, InitialWindowSize, MaxFrameSize,
// ReadBufferSize and WriteBufferSize were set by every profile and applied by
// nothing, so a profile's figures for them meant nothing. A field added
// later needs a probe here that shows where it is applied.
func TestHTTPTransportConfig_EveryFieldIsApplied(t *testing.T) {
	const v = 7 * time.Second
	probes := map[string]func(t *testing.T, c *HTTPTransportConfig){
		"EnableHTTP2": func(t *testing.T, c *HTTPTransportConfig) {
			c.EnableHTTP2 = false
			if tr := c.BuildTransport(); tr.ForceAttemptHTTP2 || tr.Protocols != nil {
				t.Error("HTTP/2 stays on")
			}
		},
		"MaxIdleConnsPerHost": func(t *testing.T, c *HTTPTransportConfig) {
			c.MaxIdleConnsPerHost = 7
			if got := c.BuildTransport().MaxIdleConnsPerHost; got != 7 {
				t.Errorf("got %d", got)
			}
		},
		"MaxConnsPerHost": func(t *testing.T, c *HTTPTransportConfig) {
			c.MaxConnsPerHost = 7
			if got := c.BuildTransport().MaxConnsPerHost; got != 7 {
				t.Errorf("got %d", got)
			}
		},
		"IdleConnTimeout": func(t *testing.T, c *HTTPTransportConfig) {
			c.IdleConnTimeout = v
			if got := c.BuildTransport().IdleConnTimeout; got != v {
				t.Errorf("got %v", got)
			}
		},
		"TCPKeepAlive": func(t *testing.T, c *HTTPTransportConfig) {
			c.TCPKeepAlive = v
			if got := c.dialer().KeepAlive; got != v {
				t.Errorf("got %v", got)
			}
		},
		"TLSHandshakeTimeout": func(t *testing.T, c *HTTPTransportConfig) {
			c.TLSHandshakeTimeout = v
			if got := c.BuildTransport().TLSHandshakeTimeout; got != v {
				t.Errorf("got %v", got)
			}
		},
		"TLSMinVersion": func(t *testing.T, c *HTTPTransportConfig) {
			c.TLSMinVersion = tls.VersionTLS13
			if got := c.BuildTransport().TLSClientConfig.MinVersion; got != tls.VersionTLS13 {
				t.Errorf("got %x", got)
			}
		},
		"DialTimeout": func(t *testing.T, c *HTTPTransportConfig) {
			c.DialTimeout = v
			if got := c.dialer().Timeout; got != v {
				t.Errorf("got %v", got)
			}
		},
		"ExpectContinueTimeout": func(t *testing.T, c *HTTPTransportConfig) {
			c.ExpectContinueTimeout = v
			if got := c.BuildTransport().ExpectContinueTimeout; got != v {
				t.Errorf("got %v", got)
			}
		},
		"ResponseHeaderTimeout": func(t *testing.T, c *HTTPTransportConfig) {
			c.ResponseHeaderTimeout = v
			if got := c.BuildTransport().ResponseHeaderTimeout; got != v {
				t.Errorf("got %v", got)
			}
		},
		"CongestionControl": func(t *testing.T, c *HTTPTransportConfig) {
			c.CongestionControl = "cubic"
			if c.dialer().Control == nil {
				t.Error("the dialer sets no algorithm")
			}
		},
		"OnCongestionError": func(t *testing.T, c *HTTPTransportConfig) {
			var calls int
			c.CongestionControl = "cargoship-test-no-such-algorithm"
			c.OnCongestionError = func(error) { calls++ }
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = ln.Close() }()
			go func() {
				if conn, err := ln.Accept(); err == nil {
					_ = conn.Close()
				}
			}()
			conn, err := c.dialer().Dial("tcp", ln.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			_ = conn.Close()
			if calls != 1 {
				t.Errorf("called %d times", calls)
			}
		},
	}

	typ := reflect.TypeOf(HTTPTransportConfig{})
	for i := 0; i < typ.NumField(); i++ {
		name := typ.Field(i).Name
		probe, ok := probes[name]
		if !ok {
			t.Errorf("HTTPTransportConfig.%s: nothing applies it to the transport or its dialer", name)
			continue
		}
		t.Run(name, func(t *testing.T) { probe(t, DefaultHTTPTransportConfig()) })
	}
}
