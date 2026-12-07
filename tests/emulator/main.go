//go:build e2e

// Command emulator runs the in-process Substrate S3/KMS emulator that the Go
// e2e suites use, as a standalone server for test harnesses outside Go. The
// dvc-cargoship plugin's real-CLI tests (#1240) start it: before them, the
// plugin was tested only against a mock `cargoship` script that implemented
// the CLI the plugin assumed, so it broke against the real one unnoticed.
//
// It listens on a free 127.0.0.1 port, creates each -bucket, prints the
// endpoint URL as its first line of stdout, and serves until stdin is closed or
// it is signalled, so a harness that dies takes the emulator with it.
//
// Build with: go build -tags e2e -o substrate-emulator ./tests/emulator
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	substrate "github.com/scttfrdmn/substrate/emulator"
)

func main() {
	var buckets bucketList
	flag.Var(&buckets, "bucket", "bucket to create before serving (repeatable)")
	flag.Parse()
	if err := run(buckets); err != nil {
		fmt.Fprintf(os.Stderr, "emulator: %v\n", err)
		os.Exit(1)
	}
}

// bucketList is a repeatable string flag.
type bucketList []string

func (b *bucketList) String() string     { return strings.Join(*b, ",") }
func (b *bucketList) Set(v string) error { *b = append(*b, v); return nil }

func run(buckets []string) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	url, err := serve(ctx)
	if err != nil {
		return err
	}
	for _, b := range buckets {
		if err := createBucket(ctx, url, b); err != nil {
			return fmt.Errorf("create bucket %s: %w", b, err)
		}
	}
	fmt.Println(url)

	stdinClosed := make(chan struct{})
	go func() {
		_, _ = io.Copy(io.Discard, os.Stdin)
		close(stdinClosed)
	}()
	select {
	case <-ctx.Done():
	case <-stdinClosed:
	}
	return nil
}

// serve starts the emulator on a free local port and returns its base URL once
// it answers its health check. It stops when ctx is done. It is the e2e suites'
// launchSubstrate (tests/e2e/quickstart_test.go).
func serve(ctx context.Context) (string, error) {
	cfg := substrate.DefaultConfig()
	// #1946: no read or write timeout. Substrate's 30s defaults cut off the
	// response of a request its handler took longer to answer, as a large
	// CompleteMultipartUpload under load: the SDK retried it, and the retry
	// found the upload completed (NoSuchUpload).
	cfg.Server.ReadTimeout, cfg.Server.WriteTimeout = "0", "0"
	cfg.EventStore.Enabled = false
	cfg.Log.Level = "error"

	state := substrate.NewMemoryStateManager()
	tc := substrate.NewTimeController(time.Now())
	registry := substrate.NewPluginRegistry()
	logger := substrate.NewDefaultLogger(slog.LevelError, false)
	store := substrate.NewEventStore(cfg.EventStore.ToEventStoreConfig(), substrate.WithTimeController(tc))
	if err := substrate.RegisterDefaultPlugins(ctx, registry, state, tc, logger, store, nil); err != nil {
		return "", fmt.Errorf("register plugins: %w", err)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", fmt.Errorf("listen: %w", err)
	}
	srv := substrate.NewServer(*cfg, registry, store, state, tc, logger)
	go func() { _ = srv.Serve(ctx, ln) }()

	url := fmt.Sprintf("http://127.0.0.1:%d", ln.Addr().(*net.TCPAddr).Port)
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url+"/health", nil)
		if err != nil {
			return "", fmt.Errorf("health request: %w", err)
		}
		if resp, err := http.DefaultClient.Do(req); err == nil {
			_ = resp.Body.Close()
			return url, nil
		}
		time.Sleep(10 * time.Millisecond)
	}
	return "", fmt.Errorf("emulator at %s did not become healthy", url)
}

// createBucket creates bucket on the emulator at url.
func createBucket(ctx context.Context, url, bucket string) error {
	cfg := aws.Config{
		Region:       "us-east-1",
		BaseEndpoint: aws.String(url),
		Credentials:  credentials.NewStaticCredentialsProvider("test", "test", ""),
	}
	c := s3.NewFromConfig(cfg, func(o *s3.Options) {
		o.UsePathStyle = true
		o.DisableLogOutputChecksumValidationSkipped = true // #1631
	})
	if _, err := c.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String(bucket)}); err != nil {
		return fmt.Errorf("create bucket: %w", err)
	}
	return nil
}
