//go:build e2e

// verify --deep against archives written by real released binaries (#322
// corpus). TestCrossVersionArchiveReadability runs only plain verify on them,
// so a deep-verify check that misreads an old archive (#1040's member sizes,
// for one) would fail a healthy backup without any test noticing.
package e2e

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestCrossVersionDeepVerify runs verify --deep on every committed chunked
// fixture whose writer recorded checksums, and requires a pass. Direct-layout
// fixtures from these releases record no per-file checksum, and v0.14.0/v0.15.0
// record no algorithm at all, so for them "unverifiable" is the honest answer
// (pinned by TestCrossVersionKnownCorruptArchivesAreNotSilentlyAccepted).
func TestCrossVersionDeepVerify(t *testing.T) {
	versions := committedFixtureVersions(t)
	if len(versions) == 0 {
		t.Fatalf("no archive fixtures under %s", archivesDir)
	}
	ran := 0
	for _, version := range versions {
		dir := filepath.Join(archivesDir, version, "chunked")
		if _, err := os.Stat(dir); err != nil {
			continue
		}
		if _, corrupt := writerCorrupt[version+"/chunked"]; corrupt {
			continue
		}
		fm := loadFixtureManifest(t, dir)
		if fixtureChecksumAlgorithm(t, dir, fm) != "sha256" {
			continue
		}
		ran++
		t.Run(version, func(t *testing.T) {
			// A bucket of its own: verify reads chunks from the bucket in the URL
			// (#335), so this doesn't collide with the readability test's.
			bucket := "deep-verify-" + strings.ReplaceAll(version, ".", "-")
			if err := createBucket(substrateURL, bucket); err != nil {
				t.Fatalf("create bucket: %v", err)
			}
			restoreObjectTree(t, bucket, dir)
			url := fmt.Sprintf("s3://%s/%s/uploads/%s", bucket, fm.Prefix, fm.UploadID)
			out, err := runCargoshipAllowErr(t, "verify", url, "--deep", "--region", "us-east-1")
			if err != nil {
				t.Errorf("verify --deep of the %s chunked archive failed: %v\n%s", version, err, out)
			}
		})
	}
	if ran == 0 {
		t.Fatal("no committed chunked fixture records checksums; the test checked nothing")
	}
}

// fixtureChecksumAlgorithm reads checksum_algorithm from the committed
// archive's own manifest.
func fixtureChecksumAlgorithm(t *testing.T, dir string, fm fixtureManifest) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dir, "objects", filepath.FromSlash(fm.ManifestKey)))
	if err != nil {
		t.Fatalf("read archive manifest: %v", err)
	}
	if strings.HasSuffix(fm.ManifestKey, ".gz") {
		zr, err := gzip.NewReader(bytes.NewReader(raw))
		if err != nil {
			t.Fatalf("gunzip %s: %v", fm.ManifestKey, err)
		}
		if raw, err = io.ReadAll(zr); err != nil {
			t.Fatalf("read %s: %v", fm.ManifestKey, err)
		}
	}
	var doc struct {
		ChecksumAlgorithm string `json:"checksum_algorithm"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("parse %s: %v", fm.ManifestKey, err)
	}
	return doc.ChecksumAlgorithm
}
