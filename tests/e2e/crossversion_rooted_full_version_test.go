//go:build e2e

package e2e

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
)

// TestCrossVersionV0431Chain_UploadRefusesTheRemovedLayout pins the format floor (#3166)
// on what v0.43.1 stored for s3://b//archives: an upload, or a chain of two,
// every object under /archives/uploads/<id>/, with each manifest moved to
// archives/uploads/<id>/, as a v0.44.0–v0.51.1 resume of such an upload left
// it, or only the head's (#2486). Option (c) of #2141 stored a full version
// on it for `upload --incremental`; that upload is refused now with the one
// message, as one on any upload a release before v0.58.0 wrote is, and
// nothing is stored. Its objects under /archives/uploads/, which no release
// since v0.58.0 reads, are only looked for there (#3167).
func TestCrossVersionV0431Chain_UploadRefusesTheRemovedLayout(t *testing.T) {
	for _, tc := range []struct {
		set      string
		onlyHead bool // only the head's manifest is moved (#2486)
	}{
		{set: "rooted-direct"},
		{set: "rooted-chain"},
		{set: "rooted-chain", onlyHead: true},
	} {
		set := tc.set
		name, bucket := set, "full-v0-43-1-"+set
		if tc.onlyHead {
			name, bucket = set+", the parent's manifest under the rooted prefix", bucket+"-parent-rooted"
		}
		t.Run(name, func(t *testing.T) {
			dir := filepath.Join(archivesDir, "v0.43.1", set)
			fm := loadFixtureManifest(t, dir)
			if err := createBucket(substrateURL, bucket); err != nil {
				t.Fatalf("create bucket: %v", err)
			}
			c := fixtureS3Client()
			ctx := context.Background()
			// Versioned, as the emulator needed before v0.136.0 to keep "/k"
			// and "k" apart (#2142).
			if _, err := c.PutBucketVersioning(ctx, &s3.PutBucketVersioningInput{Bucket: aws.String(bucket),
				VersioningConfiguration: &s3types.VersioningConfiguration{Status: s3types.BucketVersioningStatusEnabled}}); err != nil {
				t.Fatalf("enable versioning: %v", err)
			}
			restoreObjectTree(t, bucket, dir)
			// The manifests, at the keys a v0.44.0–v0.51.1 resume stored them.
			var stored []string
			for id := fm.UploadID; id != ""; {
				stored = append(stored, id)
				rooted := "/" + fixturePrefix + "/uploads/" + id + "/manifest.json.gz"
				if tc.onlyHead && len(stored) > 1 {
					id = previousOf(t, c, bucket, rooted) // left where v0.43.1 stored it
					continue
				}
				id = moveManifest2141(t, c, bucket, rooted, strings.TrimPrefix(rooted, "/"))
			}
			if set == "rooted-chain" && len(stored) < 2 {
				t.Fatalf("the fixture's head %s builds on no version", fm.UploadID)
			}

			src := t.TempDir()
			writeFile(t, filepath.Join(src, "a.txt"), "cargoship-test 2141 a\n")
			prev := filepath.Join(dir, "objects", filepath.FromSlash(strings.TrimPrefix(fm.ManifestKey, "/")))
			dest := fmt.Sprintf("s3://%s/%s", bucket, fixturePrefix)
			before := listKeys(t, bucket, "")
			// #1713: src isn't the directory the fixture was uploaded from.
			runRefused(t, "upload", src, dest, "--incremental", "--prev-manifest", prev, "--allow-mixed-roots",
				"--region", "us-east-1")
			if after := listKeys(t, bucket, ""); strings.Join(after, "\n") != strings.Join(before, "\n") {
				t.Errorf("the refused upload changed the bucket:\nbefore %q\nafter  %q", before, after)
			}
		})
	}
}

// moveManifest2141 moves the gzip-compressed manifest at from to to in
// bucket, as `aws s3 mv` does, and returns the previous_manifest_id it
// records. (Named for this test: the #2141 delete test has helpers of its
// own.)
func moveManifest2141(t *testing.T, c *s3.Client, bucket, from, to string) string {
	t.Helper()
	ctx := context.Background()
	out, err := c.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(bucket), Key: aws.String(from)})
	if err != nil {
		t.Fatalf("get %s: %v", from, err)
	}
	body, err := io.ReadAll(out.Body)
	_ = out.Body.Close()
	if err != nil {
		t.Fatalf("read %s: %v", from, err)
	}
	if _, err := c.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(bucket), Key: aws.String(to),
		Body: bytes.NewReader(body)}); err != nil {
		t.Fatalf("put %s: %v", to, err)
	}
	if _, err := c.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(bucket), Key: aws.String(from)}); err != nil {
		t.Fatalf("delete %s: %v", from, err)
	}
	zr, err := gzip.NewReader(bytes.NewReader(body))
	if err != nil {
		t.Fatalf("gunzip %s: %v", from, err)
	}
	var m struct {
		Previous string `json:"previous_manifest_id"`
	}
	if err := json.NewDecoder(zr).Decode(&m); err != nil {
		t.Fatalf("parse %s: %v", from, err)
	}
	return m.Previous
}
