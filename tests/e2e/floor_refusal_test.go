//go:build e2e

package e2e

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/scttfrdmn/cargoship/internal/floor"
	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// runRefused runs cargoship with args and asserts the format floor's
// refusal (#3166): exit 1, and the one message in what it printed. It
// returns the output.
func runRefused(t *testing.T, args ...string) string {
	t.Helper()
	out, err := runCargoshipAllowErr(t, args...)
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 1 {
		t.Fatalf("cargoship %v: %v, want exit 1, the format floor's refusal\n%s", args, err, out)
	}
	if !strings.Contains(out, floor.Message) {
		t.Fatalf("cargoship %v exited 1 without the format floor's message %q\n%s", args, floor.Message, out)
	}
	return out
}

// assertNothingWritten fails when dir, a refused restore's destination,
// holds anything.
func assertNothingWritten(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read %s: %v", dir, err)
	}
	if len(entries) != 0 {
		names := make([]string, len(entries))
		for i, e := range entries {
			names[i] = e.Name()
		}
		t.Errorf("a refused restore wrote %v into %s", names, dir)
	}
}

// TestFloor_ThisBuildsDataRoundTrips is the format floor's other half
// (#3166): what this build writes carries the marker, so its own readers
// take it. An upload of each layout, direct, chunked and under an encrypted
// manifest, passes verify --deep and restores byte for byte. Its manifest
// requires the floor's feature, and the encrypted one, which only a reader
// that checks the floor after decrypting it reads, restores too.
func TestFloor_ThisBuildsDataRoundTrips(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
	}{
		{"direct", []string{"--direct-upload"}},
		{"chunked", []string{"--direct-upload-threshold-mb", "0"}},
		{"encrypted manifest", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bucket := "floor-round-trip-" + strings.ReplaceAll(tc.name, " ", "-")
			if err := createBucket(substrateURL, bucket); err != nil {
				t.Fatalf("create bucket: %v", err)
			}
			args := tc.args
			if args == nil {
				args = []string{"--kms-key-id", createFixtureKMSKey(t, "floor round trip"), "--encrypt-manifest"}
			}
			src := t.TempDir()
			files := map[string]string{
				"a.txt":                      "cargoship-test: written at the floor, a\n",
				filepath.Join("d", "b.txt"):  "cargoship-test: written at the floor, b\n",
				filepath.Join("d", "e", "c"): strings.Repeat("cargoship-test: c\n", 4096),
			}
			for rel, body := range files {
				if err := os.MkdirAll(filepath.Join(src, filepath.Dir(rel)), 0o755); err != nil {
					t.Fatal(err)
				}
				writeFile(t, filepath.Join(src, rel), body)
			}
			out := runCargoship(t, append([]string{"upload", src, "s3://" + bucket + "/fl", "--region", "us-east-1"}, args...)...)
			id := extractUploadID(t, out)
			url := "s3://" + bucket + "/fl/uploads/" + id

			if tc.name != "encrypted manifest" {
				m, err := manifest.DownloadFromS3(context.Background(), fixtureS3Client(), bucket, "fl", id)
				if err != nil {
					t.Fatalf("read the manifest of %s: %v", url, err)
				}
				if !slices.Contains(m.RequiredFeatures, manifest.FormatFeatureFloor) {
					t.Errorf("the manifest of %s requires %q, not the format floor's %q", url, m.RequiredFeatures, manifest.FormatFeatureFloor)
				}
			}
			runCargoship(t, "verify", url, "--deep", "--region", "us-east-1")
			dest := t.TempDir()
			runCargoship(t, "restore", url, dest, "--all", "--region", "us-east-1")
			for rel, body := range files {
				got, err := os.ReadFile(findFileByBase(t, dest, filepath.Base(rel)))
				if err != nil || string(got) != body {
					t.Errorf("restore of %s: %s: %d bytes (%v), want the %d written", url, rel, len(got), err, len(body))
				}
			}
		})
	}
}
