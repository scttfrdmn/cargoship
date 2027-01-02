//go:build compat

package compat

import (
	"archive/tar"
	"bufio"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/scttfrdmn/cargoship/internal/testenv"
)

// releases are the released versions the lane runs against this build:
//   - v0.51.1, the latest release before the accrual ledger;
//   - v0.44.0, the first that refuses a store it can't parse (#1053) and
//     merges concurrent saves (#1031);
//   - v0.14.0, the first with the S3 budget store, the oldest a fleet can
//     share a store with.
var releases = []string{"v0.51.1", "v0.44.0", "v0.14.0"}

// ledgerReleases are the releases that read and write the accrual ledger in
// format 1, which TestLedgerReleaseFailsClosedOnSmallObjectsOrResumed
// (#2306) and TestLedgerReleaseRefusesAStandardUploadsFirstStore (#3011) run
// against this build:
//   - v0.52.2, the latest v0.52.x, whose save rewrote a document without
//     the fields v0.53.0 added to its entries;
//   - v0.53.0, which added them, and wrote them in format 1.
var ledgerReleases = []string{"v0.52.2", "v0.53.0"}

// format2Releases are the releases that read and write the accrual ledger
// in format 2 (#2306), which TestLedgerReleaseRefusesAnAdoptionDatedBeforeItsSnapshot
// (#3011's review, round 2) runs against this build:
//   - v0.54.0, the first;
//   - v0.56.0, the latest.
var format2Releases = []string{"v0.54.0", "v0.56.0"}

// floorReleases are the releases the format floor's cases (#3166,
// floor_test.go) run against this build:
//   - v0.57.0, the last release before the floor;
//   - v0.51.1, of v0.51.0, the first minor whose readers refuse a manifest
//     that requires a format feature they don't know (#1504), as the floor's
//     marker is to them.
var floorReleases = []string{"v0.57.0", "v0.51.1"}

// releaseRepo is where the releases are published.
const releaseRepo = "scttfrdmn/cargoship"

// fetched is each version's fetch, made once per run.
var fetched sync.Map // version → *fetch

type fetch struct {
	once sync.Once
	bin  string
	err  error
	// fatal marks an error that is a finding, not an outage: a download that
	// doesn't match its release's checksum, or a binary that reports another
	// version.
	fatal bool
}

// releasedBinary returns the path of version's released cargoship binary for
// this host: downloaded with gh, or taken from the cache, checked against the
// release's checksums.txt, and asked its version. When it can't be fetched,
// the test is skipped loudly; when it fails a check, the test fails.
func releasedBinary(t *testing.T, version string) string {
	t.Helper()
	v, _ := fetched.LoadOrStore(version, &fetch{})
	f := v.(*fetch)
	f.once.Do(func() { f.bin, f.fatal, f.err = fetchRelease(version) })
	switch {
	case f.err == nil:
		return f.bin
	case f.fatal:
		t.Fatalf("%s: %v", version, f.err)
	default:
		skipLoudly(t, "%s's released binary is unavailable, so the lane does NOT test it: %v", version, f.err)
	}
	return ""
}

// skipLoudly skips t with msg, as a warning annotation under GitHub Actions,
// or fails it when CARGOSHIP_COMPAT_REQUIRE is set.
func skipLoudly(t *testing.T, format string, args ...any) {
	t.Helper()
	msg := strings.Join(strings.Fields(fmt.Sprintf(format, args...)), " ")
	if os.Getenv("CARGOSHIP_COMPAT_REQUIRE") != "" {
		t.Fatal(msg)
	}
	if os.Getenv("GITHUB_ACTIONS") == "true" {
		fmt.Printf("::warning title=compat lane::%s\n", msg)
	}
	t.Skip("SKIPPED: " + msg)
}

// assetName is version's release archive for this host, as goreleaser names
// it.
func assetName(version string) (string, error) {
	arch := map[string]string{"amd64": "x86_64", "arm64": "arm64"}[runtime.GOARCH]
	if (runtime.GOOS != "darwin" && runtime.GOOS != "linux") || arch == "" {
		return "", fmt.Errorf("no release archive is published for %s/%s", runtime.GOOS, runtime.GOARCH)
	}
	return fmt.Sprintf("cargoship_%s_%s_%s.tar.gz", strings.TrimPrefix(version, "v"), runtime.GOOS, arch), nil
}

// cacheDir is where downloads are kept between runs, one directory per
// version.
func cacheDir() string {
	if d := os.Getenv("CARGOSHIP_COMPAT_CACHE"); d != "" {
		return d
	}
	return filepath.Join(os.TempDir(), "cargoship-compat-releases")
}

// fetchRelease returns the path of version's binary, extracted from its
// verified release archive.
func fetchRelease(version string) (bin string, fatal bool, err error) {
	asset, err := assetName(version)
	if err != nil {
		return "", false, err
	}
	dir := filepath.Join(cacheDir(), version)
	archive := filepath.Join(dir, asset)
	if verifyChecksum(dir, asset) != nil {
		// Not cached, or cached and damaged: fetch it afresh.
		if err := download(version, asset, dir); err != nil {
			return "", false, err
		}
		if err := verifyChecksum(dir, asset); err != nil {
			return "", true, err
		}
	}
	bin = filepath.Join(binDir, version, "cargoship")
	if err := extractBinary(archive, bin); err != nil {
		return "", true, fmt.Errorf("extract %s: %w", asset, err)
	}
	if err := checkVersion(bin, version); err != nil {
		return "", true, err
	}
	return bin, false, nil
}

// download fetches asset and the release's checksums.txt into dir with gh,
// through a scratch directory so an interrupted download leaves no partial
// file in the cache.
func download(version, asset, dir string) error {
	if _, err := exec.LookPath("gh"); err != nil {
		return fmt.Errorf("the gh CLI isn't installed: %w", err)
	}
	if err := os.MkdirAll(cacheDir(), 0o755); err != nil {
		return err
	}
	tmp, err := os.MkdirTemp(cacheDir(), "download-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(tmp) }()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "gh", "release", "download", version,
		"--repo", releaseRepo, "--pattern", asset, "--pattern", "checksums.txt", "--dir", tmp)
	// gh reaches GitHub, so it runs with the fetch-tool environment, outside
	// the network block (#3235). Under the block, every released binary was
	// skipped on a cold cache, and the lane passed.
	if err := testenv.UseFetchToolEnv(cmd); err != nil {
		return err
	}
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("gh release download %s: %w: %s (gh needs GH_TOKEN or GH_CONFIG_DIR under the test's isolated HOME)",
			version, err, strings.TrimSpace(string(out)))
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	for _, name := range []string{asset, "checksums.txt"} {
		if err := os.Rename(filepath.Join(tmp, name), filepath.Join(dir, name)); err != nil {
			return fmt.Errorf("cache %s: %w", name, err)
		}
	}
	return nil
}

// verifyChecksum checks dir's asset against the SHA-256 that dir's
// checksums.txt gives for it.
func verifyChecksum(dir, asset string) error {
	want, err := listedChecksum(filepath.Join(dir, "checksums.txt"), asset)
	if err != nil {
		return err
	}
	f, err := os.Open(filepath.Join(dir, asset))
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return err
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != want {
		return fmt.Errorf("%s has SHA-256 %s, but its release's checksums.txt lists %s", asset, got, want)
	}
	return nil
}

// listedChecksum returns the SHA-256 checksums.txt lists for asset.
func listedChecksum(path, asset string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) == 2 && fields[1] == asset {
			return fields[0], nil
		}
	}
	if err := sc.Err(); err != nil {
		return "", err
	}
	return "", fmt.Errorf("%s lists no checksum for %s", path, asset)
}

// extractBinary writes the cargoship executable in a release archive to bin.
func extractBinary(archive, bin string) error {
	f, err := os.Open(archive)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return errors.New("the archive holds no cargoship executable")
		}
		if err != nil {
			return err
		}
		if h.Typeflag != tar.TypeReg || filepath.Base(h.Name) != "cargoship" {
			continue
		}
		if err := os.MkdirAll(filepath.Dir(bin), 0o755); err != nil {
			return err
		}
		out, err := os.OpenFile(bin, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755)
		if err != nil {
			return err
		}
		if _, err := io.Copy(out, tr); err != nil { //nolint:gosec // a release archive checked against its checksum
			_ = out.Close()
			return err
		}
		return out.Close()
	}
}

// checkVersion runs bin --version and checks it is version: a mislabelled
// binary would test the wrong release under the right name.
func checkVersion(bin, version string) error {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	out, err := exec.CommandContext(ctx, bin, "--version").CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s --version: %w: %s", bin, err, out)
	}
	bare := strings.TrimPrefix(version, "v")
	if !slices.ContainsFunc(strings.Fields(string(out)), func(f string) bool { return strings.TrimPrefix(f, "v") == bare }) {
		return fmt.Errorf("the %s binary reports version %q", version, strings.TrimSpace(string(out)))
	}
	return nil
}
