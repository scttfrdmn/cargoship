//go:build compat

// Package compat is the released-binary compatibility lane (#1444): it runs
// RELEASED cargoship binaries and the current build against the same budget
// store, and checks that neither loses or changes what the other recorded.
//
// The budget store is shared by every agent that points at it, and a fleet
// upgrades one agent at a time, so an old binary and a new one write the same
// objects. An old binary drops any field it doesn't know when it rewrites an
// object, and it never checks the store's version (#1444's design, §2.1).
// Tests built from the current tree can't show what a released binary does
// with a store this build wrote; only the released binary can. So the lane
// downloads them (releases_test.go) and drives each against the in-process
// Substrate S3 emulator and against a local file store
// (budget_store_test.go).
//
// The accrual ledger's cases (accrual_test.go) check what #1444 §2.6 asks:
// an old binary's upload, sync cycle, budget set and remove, and trim at the
// record cap leave every accrual object byte-for-byte unchanged; this build
// adopts each old record once, and an old trim changes no accrual total; and
// this build never rewrites an accrual document of a newer format, or one it
// can't read. The releases that read and write the ledger themselves
// (ledgerReleases) refuse a document that holds what they would erase, and
// leave it as it was (#2306). Until enforcement moves to the accrual ledger
// (#1444's PR 7), this build warns of such a document and carries on with
// the records; from PR 7 it refuses.
//
// Since the format floor (#3166) the lane also checks the floor both ways
// (floor_test.go): this build refuses every upload, chain and config file a
// release before v0.58.0 wrote, with the one message and exit code 1, and
// changes nothing; such a release refuses every upload this build writes,
// as needing a newer cargoship; and this build reads its own, an encrypted
// manifest and a compaction included. The budget store isn't under the
// floor, so its cases stand.
//
// Run with:
//
//	go test -tags compat -v ./tests/compat/ -timeout 15m
//
// The tests fetch nothing (#3235): they run in the network block, and read
// the releases from a cache that scripts/ci/compat-fetch.sh fills, with gh,
// before them. Run it first, with gh authenticated (gh auth login, or
// GH_TOKEN), and the module cache filled for the build of this tree:
//
//	go mod download
//	bash scripts/ci/compat-fetch.sh
//
// The cache is $CARGOSHIP_COMPAT_CACHE, one directory per version (default:
// cargoship-compat-releases under the temp directory), for the script and
// the tests alike. A release not in it is skipped loudly (a GitHub Actions
// warning in CI); set CARGOSHIP_COMPAT_REQUIRE to fail instead, as CI does.
//
// CI runs the lane in .github/workflows/compat.yml, on a change to the code
// the build under test is made from or to the lane.
package compat

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	substrate "github.com/scttfrdmn/substrate/emulator"

	"github.com/scttfrdmn/cargoship/internal/testenv"
)

var (
	// substrateURL is the emulator's endpoint.
	substrateURL string
	// currentBin is the cargoship binary built from this tree.
	currentBin string
	// binDir holds the binaries this run built or extracted.
	binDir string
)

func TestMain(m *testing.M) {
	os.Exit(run(m))
}

func run(m *testing.M) int {
	url, cancel, err := launchSubstrate()
	if err != nil {
		fmt.Fprintf(os.Stderr, "compat: start emulator: %v\n", err)
		return 1
	}
	defer cancel()
	substrateURL = url
	// Point every binary's SDK at the emulator: AWS_ENDPOINT_URL is read by
	// every release's SDK, and a 127.0.0.1 endpoint makes S3 path-style.
	for k, v := range map[string]string{
		"AWS_ENDPOINT_URL":      url,
		"AWS_ACCESS_KEY_ID":     "test",
		"AWS_SECRET_ACCESS_KEY": "test",
		"AWS_REGION":            "us-east-1",
	} {
		if err := os.Setenv(k, v); err != nil {
			fmt.Fprintf(os.Stderr, "compat: set %s: %v\n", k, err)
			return 1
		}
	}

	binDir, err = os.MkdirTemp("", "cargoship-compat-bin")
	if err != nil {
		fmt.Fprintf(os.Stderr, "compat: %v\n", err)
		return 1
	}
	defer func() { _ = os.RemoveAll(binDir) }()
	currentBin = filepath.Join(binDir, "current", "cargoship")
	if err := buildCargoship(currentBin); err != nil {
		fmt.Fprintf(os.Stderr, "compat: build cargoship: %v\n", err)
		return 1
	}
	return m.Run()
}

// buildCargoship builds this tree's cargoship binary at bin. go runs in the
// network block and fetches nothing (testenv.RunGo, #3235): a cold module
// cache fails the build with what to run first.
func buildCargoship(bin string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	_, err := testenv.RunGo(ctx, ".", nil, "build", "-o", bin, "../../cmd/cargoship")
	return err
}

// launchSubstrate starts an in-process Substrate S3 emulator on a free local
// port and returns its base URL and a func that stops it, as tests/e2e does.
func launchSubstrate() (string, context.CancelFunc, error) {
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
	if err := substrate.RegisterDefaultPlugins(context.Background(), registry, state, tc, logger, store, nil); err != nil {
		return "", nil, fmt.Errorf("register plugins: %w", err)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", nil, fmt.Errorf("listen: %w", err)
	}
	srv := substrate.NewServer(*cfg, registry, store, state, tc, logger)
	ctx, cancel := context.WithCancel(context.Background())
	go func() { _ = srv.Serve(ctx, ln) }()

	url := fmt.Sprintf("http://%s", ln.Addr().String())
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url+"/health", nil)
		if err != nil {
			cancel()
			return "", nil, err
		}
		if resp, err := http.DefaultClient.Do(req); err == nil {
			_ = resp.Body.Close()
			return url, cancel, nil
		}
	}
	cancel()
	return "", nil, fmt.Errorf("emulator did not become healthy")
}
