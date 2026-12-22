//go:build e2e

package e2e

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestCrossVersionRootedChain_BuildsAFullVersion pins option (c) of #2141 on
// what v0.43.1 stored for s3://b//archives: an upload, or a chain of two,
// every object under /archives/uploads/<id>/, with each manifest moved to
// archives/uploads/<id>/, as a v0.44.0–v0.51.1 resume of such an upload left
// it. A version built on it wouldn't restore its files, so `upload
// --incremental` on it stores a full version instead. That version builds on
// nothing, continues the dataset, names no key of the versions v0.43.1
// stored, and passes verify --deep and a restore --all; the next version
// builds on it.
//
// #2486: the same resume of a v0.43.1 child moved only the child's manifest,
// so its parent's is still under /archives/uploads/<id>/. sync and upload read
// a chain only at archives/uploads/, so upload refused with NoSuchKey and
// advised a new dataset; it reads the parent there now, and stores the full
// version.
func TestCrossVersionRootedChain_BuildsAFullVersion(t *testing.T) {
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
			head, err := manifest.DownloadFromS3(ctx, c, bucket, fixturePrefix, fm.UploadID)
			if err != nil {
				t.Fatalf("read the head: %v", err)
			}
			dataset := head.DatasetID
			if dataset == "" {
				dataset = stored[len(stored)-1]
			}

			src := t.TempDir()
			writeFile(t, filepath.Join(src, "a.txt"), "cargoship-test 2141 a\n")
			if err := os.MkdirAll(filepath.Join(src, "d"), 0o755); err != nil {
				t.Fatal(err)
			}
			writeFile(t, filepath.Join(src, "d", "b.txt"), "cargoship-test 2141 b\n")
			// #2483 review, I1: and the dataset's files, as a run on the same
			// tree finds them. The full version builds on nothing, so one
			// that leaves out most of them is refused, as sync's is (#1639).
			for _, id := range stored {
				v, _, err := manifest.DownloadFromS3WithOptions(ctx, c, nil, bucket, fixturePrefix, id,
					manifest.DownloadOptions{RootedLocation: true})
				if err != nil {
					t.Fatalf("read upload %s: %v", id, err)
				}
				for _, f := range v.Files {
					rel, ok := strings.CutPrefix(f.Path, v.SourcePath+"/")
					if !ok {
						t.Fatalf("file %s of upload %s is outside its source %s", f.Path, id, v.SourcePath)
					}
					if err := os.MkdirAll(filepath.Join(src, filepath.Dir(filepath.FromSlash(rel))), 0o755); err != nil {
						t.Fatal(err)
					}
					writeFile(t, filepath.Join(src, filepath.FromSlash(rel)), "cargoship-test 2141 "+rel+"\n")
				}
			}
			prev := filepath.Join(dir, "objects", filepath.FromSlash(strings.TrimPrefix(fm.ManifestKey, "/")))
			dest := fmt.Sprintf("s3://%s/%s", bucket, fixturePrefix)
			before := listKeys(t, bucket, fixturePrefix+"/uploads/")
			// #1713: src isn't the directory the fixture was uploaded from.
			out := runCargoship(t, "upload", src, dest, "--incremental", "--prev-manifest", prev, "--allow-mixed-roots",
				"--region", "us-east-1")
			if !strings.Contains(out, "#2141") || !strings.Contains(out, "full version") {
				t.Errorf("upload doesn't say why it stores a full version:\n%s", out)
			}
			if strings.Contains(out, "NoSuchKey") {
				t.Errorf("upload says a manifest of the chain wasn't found:\n%s", out)
			}
			full := newUploadID2141(t, bucket, before)
			m, err := manifest.DownloadFromS3(ctx, c, bucket, fixturePrefix, full)
			if err != nil {
				t.Fatalf("read the full version: %v", err)
			}
			if m.PreviousManifestID != "" || m.SyncType != manifest.SyncTypeFull {
				t.Errorf("upload %s builds on %q, as a %q version: want a full one", full, m.PreviousManifestID, m.SyncType)
			}
			if m.DatasetID != dataset {
				t.Errorf("upload %s is of dataset %q, want %q, the one it continues", full, m.DatasetID, dataset)
			}
			own := fixturePrefix + "/uploads/" + full + "/"
			at := manifest.NewObjectKeys(m, fixturePrefix) // a chunked version's keys are relative to its prefix
			for _, f := range m.Files {
				if k := at.Key(f.S3Key); !strings.HasPrefix(k, own) {
					t.Errorf("file %s is at %s, not under %s", f.Path, k, own)
				}
				for _, id := range stored {
					if strings.Contains(f.S3Key, id) {
						t.Errorf("file %s names %s, a key of upload %s that v0.43.1 stored", f.Path, f.S3Key, id)
					}
				}
			}
			for _, ch := range m.Chunks {
				if k := at.Key(ch.S3Key); !strings.HasPrefix(k, own) {
					t.Errorf("chunk %s is not under %s", k, own)
				}
			}
			url := dest + "/uploads/" + full
			runCargoship(t, "verify", url, "--deep", "--region", "us-east-1")
			restoreDir := t.TempDir()
			runCargoship(t, "restore", url, restoreDir, "--all", "--region", "us-east-1")
			for base, body := range map[string]string{"a.txt": "cargoship-test 2141 a\n", "b.txt": "cargoship-test 2141 b\n"} {
				got, err := os.ReadFile(findFileByBase(t, restoreDir, base))
				if err != nil || string(got) != body {
					t.Errorf("restore of the full version: %s: %q, %v", base, got, err)
				}
			}
		})
	}
}

// newUploadID2141 returns the one upload ID with a key under
// archives/uploads/ in bucket that no key of before names.
func newUploadID2141(t *testing.T, bucket string, before []string) string {
	t.Helper()
	seen := map[string]bool{}
	for _, k := range before {
		seen[strings.SplitN(strings.TrimPrefix(k, fixturePrefix+"/uploads/"), "/", 2)[0]] = true
	}
	var found []string
	for _, k := range listKeys(t, bucket, fixturePrefix+"/uploads/") {
		id := strings.SplitN(strings.TrimPrefix(k, fixturePrefix+"/uploads/"), "/", 2)[0]
		if !seen[id] {
			seen[id] = true
			found = append(found, id)
		}
	}
	if len(found) != 1 {
		t.Fatalf("want one new upload under %s/uploads/, found %q", fixturePrefix, found)
	}
	return found[0]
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
