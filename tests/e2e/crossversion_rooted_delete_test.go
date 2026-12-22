//go:build e2e

package e2e

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
)

// TestCrossVersionRootedChain_Delete pins #2141's delete on the chain v0.43.1
// stored for s3://b//archives, every version of it under
// /archives/uploads/<id>/, manifest and all (M1 of the #2139 review). The
// bucket is versioned, which the emulator needed before v0.136.0 to keep "/k"
// and "k" apart (#2142); it keeps them apart in any bucket now, as S3 does.
//
//   - The delete of a version the next one builds on is refused: the guard
//     lists /archives/uploads/ too, and finds the dependent there. It listed
//     only archives/uploads/, and the delete stranded it.
//   - With a copy of that version at archives/uploads/<id>/, as one was made
//     so a release before v0.53.0 could read it, the delete is refused: the
//     copy's keys name the original's objects, and #2139 as first written
//     deleted the original's chunk with the copy's.
//   - The newest version, which nothing builds on, is deleted whole, and the
//     version it built on still verifies.
func TestCrossVersionRootedChain_Delete(t *testing.T) {
	dir := filepath.Join(archivesDir, "v0.43.1", "rooted-chain")
	fm := loadFixtureManifest(t, dir)
	for _, tc := range []string{"dependent", "copy", "newest"} {
		t.Run(tc, func(t *testing.T) {
			bucket := "delete-v0-43-1-rooted-chain-" + tc
			if err := createBucket(substrateURL, bucket); err != nil {
				t.Fatalf("create bucket: %v", err)
			}
			c := fixtureS3Client()
			ctx := context.Background()
			if _, err := c.PutBucketVersioning(ctx, &s3.PutBucketVersioningInput{Bucket: aws.String(bucket),
				VersioningConfiguration: &s3types.VersioningConfiguration{Status: s3types.BucketVersioningStatusEnabled}}); err != nil {
				t.Fatalf("enable versioning: %v", err)
			}
			restoreObjectTree(t, bucket, dir)
			head := fm.UploadID
			parent := previousOf(t, c, bucket, "/"+fixturePrefix+"/uploads/"+head+"/manifest.json.gz")
			if parent == "" {
				t.Fatalf("the fixture's head %s builds on no version", head)
			}
			url := func(id string) string { return "s3://" + bucket + "/" + fixturePrefix + "/uploads/" + id }

			switch tc {
			case "dependent":
				before := listKeys(t, bucket, "")
				out, err := runCargoshipAllowErr(t, "delete", url(parent), "--region", "us-east-1", "--yes")
				if err == nil {
					t.Fatalf("the delete of %s, which %s builds on, exited 0:\n%s", parent, head, out)
				}
				if want := "1 dependent upload(s) (" + head + ") would be stranded"; !strings.Contains(out, want) {
					t.Errorf("the refusal doesn't say %q:\n%s", want, out)
				}
				if after := listKeys(t, bucket, ""); strings.Join(after, "\n") != strings.Join(before, "\n") {
					t.Errorf("the refused delete changed the bucket:\nbefore %q\nafter  %q", before, after)
				}
			case "copy":
				rooted := "/" + fixturePrefix + "/uploads/" + parent + "/"
				for _, k := range listKeys(t, bucket, rooted) {
					copyObject(t, c, bucket, k, fixturePrefix+"/uploads/"+parent+"/"+strings.TrimPrefix(k, rooted))
				}
				before := listKeys(t, bucket, "")
				out, err := runCargoshipAllowErr(t, "delete", url(parent), "--region", "us-east-1", "--yes")
				if err == nil {
					t.Fatalf("the delete of the copy of %s exited 0:\n%s", parent, out)
				}
				if want := "a final manifest of it is stored under both"; !strings.Contains(out, want) {
					t.Errorf("the refusal doesn't say %q:\n%s", want, out)
				}
				if after := listKeys(t, bucket, ""); strings.Join(after, "\n") != strings.Join(before, "\n") {
					t.Errorf("the refused delete changed the bucket:\nbefore %q\nafter  %q", before, after)
				}
			case "newest":
				runCargoship(t, "delete", url(head), "--region", "us-east-1", "--yes")
				if left := listKeys(t, bucket, "/"+fixturePrefix+"/uploads/"+head+"/"); len(left) > 0 {
					t.Errorf("the delete of %s left %q", head, left)
				}
				runCargoship(t, "verify", url(parent), "--deep", "--region", "us-east-1")
			}
		})
	}
}

// previousOf returns the previous_manifest_id the gzip-compressed manifest
// at key in bucket records.
func previousOf(t *testing.T, c *s3.Client, bucket, key string) string {
	t.Helper()
	out, err := c.GetObject(context.Background(), &s3.GetObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)})
	if err != nil {
		t.Fatalf("get %s: %v", key, err)
	}
	defer func() { _ = out.Body.Close() }()
	zr, err := gzip.NewReader(out.Body)
	if err != nil {
		t.Fatalf("gunzip %s: %v", key, err)
	}
	var m struct {
		Previous string `json:"previous_manifest_id"`
	}
	if err := json.NewDecoder(zr).Decode(&m); err != nil {
		t.Fatalf("parse %s: %v", key, err)
	}
	return m.Previous
}

// copyObject copies the object at from to to in bucket, as `aws s3 cp` does.
func copyObject(t *testing.T, c *s3.Client, bucket, from, to string) {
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
}
