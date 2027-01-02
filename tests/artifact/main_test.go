//go:build integration

// Package artifact runs a cargoship binary through upload, verify and
// restore --all, and checks that every file comes back byte-identical (#3119).
//
// The rest of the integration suite tests this tree's packages in process. This
// package tests a built binary. When CARGOSHIP_RELEASE_BINARY names one, as in
// the Release workflow, that binary is the one a release ships: the
// linux/amd64 binary downloaded from the draft, checked against its signed
// checksums.txt. Otherwise it builds one from this tree. Either way it logs a
// VERIFICATION_ARTIFACT line, which names the binary it ran by its SHA-256, for
// the release lane to check and for scripts/ci/verification-report.sh to
// report.
//
// It runs against real S3 when CARGOSHIP_ENABLE_S3_INTEGRATION_TESTS=1, in the
// bucket named by CARGOSHIP_TEST_BUCKET, and against the in-process Substrate
// emulator otherwise.
//
// Run with:
//
//	go test -tags integration -v ./tests/artifact/
//	CARGOSHIP_RELEASE_BINARY=/path/to/cargoship CARGOSHIP_RELEASE_VERSION=0.58.0 \
//	  go test -tags integration -v ./tests/artifact/
package artifact

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	substrate "github.com/scttfrdmn/substrate/emulator"

	"github.com/scttfrdmn/cargoship/internal/testenv"
)

// Isolate HOME, the XDG dirs and the AWS config before TestMain runs. The
// binary under test inherits os.Environ(), so it never reads or writes the
// developer's real ~/.cargoship* files or AWS profile (#1048).
func init() { testenv.Isolate() }

const (
	// releaseBinaryEnv names the binary to test, as the Release workflow sets it.
	releaseBinaryEnv = "CARGOSHIP_RELEASE_BINARY"
	// releaseVersionEnv is the version that binary must report, without a "v".
	releaseVersionEnv = "CARGOSHIP_RELEASE_VERSION"
	// emulatorBucket is the bucket created in the emulator.
	emulatorBucket = "cargoship-artifact-test"
)

// The binary under test and where it runs, set by TestMain.
var (
	// bin is the path of the cargoship binary under test.
	bin string
	// binSource is "release" for the binary releaseBinaryEnv names, "build" for
	// one built from this tree.
	binSource string
	// binSHA256 is the SHA-256 of bin, in hex.
	binSHA256 string
	// bucket and region are where the uploads go.
	bucket, region string
	// substrateURL is the emulator's endpoint, empty against real S3.
	substrateURL string
)

func TestMain(m *testing.M) {
	code, err := run(m)
	if err != nil {
		fmt.Fprintf(os.Stderr, "artifact: %v\n", err)
		os.Exit(1)
	}
	os.Exit(code)
}

// run sets up the bucket and the binary, then runs the tests.
func run(m *testing.M) (int, error) {
	region = os.Getenv("AWS_REGION")
	if region == "" {
		region = "us-east-1"
	}
	if os.Getenv("CARGOSHIP_ENABLE_S3_INTEGRATION_TESTS") == "1" {
		bucket = os.Getenv("CARGOSHIP_TEST_BUCKET")
		if bucket == "" {
			return 0, errors.New("CARGOSHIP_ENABLE_S3_INTEGRATION_TESTS=1 needs CARGOSHIP_TEST_BUCKET, the real test bucket")
		}
	} else {
		url, cancel, err := launchSubstrate()
		if err != nil {
			return 0, fmt.Errorf("start the emulator: %w", err)
		}
		defer cancel()
		substrateURL = url
		bucket = emulatorBucket
		for k, v := range map[string]string{
			"AWS_ENDPOINT_URL":      url,
			"AWS_ACCESS_KEY_ID":     "test",
			"AWS_SECRET_ACCESS_KEY": "test",
			"AWS_REGION":            region,
		} {
			if err := os.Setenv(k, v); err != nil {
				return 0, fmt.Errorf("set %s: %w", k, err)
			}
		}
		if err := createBucket(url, bucket); err != nil {
			return 0, fmt.Errorf("create bucket %s: %w", bucket, err)
		}
	}

	path, source, cleanup, err := binaryUnderTest()
	if err != nil {
		return 0, err
	}
	defer cleanup()
	sum, err := fileSHA256(path)
	if err != nil {
		return 0, fmt.Errorf("hash %s: %w", path, err)
	}
	bin, binSource, binSHA256 = path, source, sum
	if want := os.Getenv(releaseVersionEnv); want != "" {
		if err := checkVersion(path, want); err != nil {
			return 0, err
		}
	}
	return m.Run(), nil
}

// binaryUnderTest returns the binary releaseBinaryEnv names, or builds one from
// this tree when it is unset. A name that isn't an executable file is an
// error, not a reason to build one: the release lane must test the release's
// binary or fail.
func binaryUnderTest() (path, source string, cleanup func(), err error) {
	if p := os.Getenv(releaseBinaryEnv); p != "" {
		fi, statErr := os.Stat(p)
		if statErr != nil {
			return "", "", nil, fmt.Errorf("%s=%s: %w", releaseBinaryEnv, p, statErr)
		}
		if !fi.Mode().IsRegular() || fi.Mode().Perm()&0o111 == 0 {
			return "", "", nil, fmt.Errorf("%s=%s is not an executable file (mode %v)", releaseBinaryEnv, p, fi.Mode())
		}
		return p, "release", func() {}, nil
	}
	dir, err := os.MkdirTemp("", "cargoship-artifact-bin")
	if err != nil {
		return "", "", nil, err
	}
	p := filepath.Join(dir, "cargoship")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	// -trimpath and CGO_ENABLED=0, as .goreleaser.yml builds a release. The
	// go tool runs with the fetch-tool environment, outside the network
	// block, so a cold module cache can download (#3235).
	cmd := exec.CommandContext(ctx, "go", "build", "-trimpath", "-o", p, "../../cmd/cargoship")
	if err := testenv.UseFetchToolEnv(cmd, "CGO_ENABLED=0"); err != nil {
		_ = os.RemoveAll(dir)
		return "", "", nil, err
	}
	if out, err := cmd.CombinedOutput(); err != nil {
		_ = os.RemoveAll(dir)
		return "", "", nil, fmt.Errorf("build cargoship: %w\n%s", err, out)
	}
	return p, "build", func() { _ = os.RemoveAll(dir) }, nil
}

// checkVersion fails unless the binary reports the version want: "0.58.0",
// followed by the commit and build date in a release build.
func checkVersion(path, want string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, path, "--version").Output()
	if err != nil {
		return fmt.Errorf("%s --version: %w", path, err)
	}
	got := strings.TrimSpace(string(out))
	if got != want && !strings.HasPrefix(got, want+" ") {
		return fmt.Errorf("%s reports version %q, want %s (%s)", path, got, want, releaseVersionEnv)
	}
	return nil
}

// fileSHA256 returns the SHA-256 of the file at path, in hex.
func fileSHA256(path string) (string, error) {
	f, err := os.Open(path) // #nosec G304 -- a test's own file
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// createBucket creates a bucket in the emulator at baseURL.
func createBucket(baseURL, name string) error {
	client := s3.NewFromConfig(aws.Config{
		Region:       region,
		BaseEndpoint: aws.String(baseURL),
		Credentials:  credentials.NewStaticCredentialsProvider("test", "test", ""),
	}, func(o *s3.Options) { o.UsePathStyle = true })
	_, err := client.CreateBucket(context.Background(), &s3.CreateBucketInput{Bucket: aws.String(name)})
	return err
}

// launchSubstrate starts an in-process Substrate emulator on a free local port
// and returns its base URL and a func that stops it. It is the e2e suite's.
func launchSubstrate() (string, context.CancelFunc, error) {
	cfg := substrate.DefaultConfig()
	// #1946: no read or write timeout. Substrate's 30s defaults cut off the
	// response of a request its handler took longer to answer.
	cfg.Server.ReadTimeout, cfg.Server.WriteTimeout = "0", "0"
	cfg.EventStore.Enabled = false
	cfg.Log.Level = "error"

	state := substrate.NewMemoryStateManager()
	tc := substrate.NewTimeController(time.Now())
	registry := substrate.NewPluginRegistry()
	logger := substrate.NewDefaultLogger(slog.LevelError, false)
	store := substrate.NewEventStore(cfg.EventStore.ToEventStoreConfig(), substrate.WithTimeController(tc))

	ctx := context.Background()
	if err := substrate.RegisterDefaultPlugins(ctx, registry, state, tc, logger, store, nil); err != nil {
		return "", nil, fmt.Errorf("register plugins: %w", err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", nil, fmt.Errorf("listen: %w", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port

	srv := substrate.NewServer(*cfg, registry, store, state, tc, logger)
	srvCtx, cancel := context.WithCancel(context.Background())
	go func() { _ = srv.Serve(srvCtx, ln) }()

	baseURL := fmt.Sprintf("http://127.0.0.1:%d", port)
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if resp, pingErr := http.Get(baseURL + "/health"); pingErr == nil { //nolint:noctx
			_ = resp.Body.Close()
			return baseURL, cancel, nil
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	return "", nil, errors.New("emulator did not become healthy")
}
