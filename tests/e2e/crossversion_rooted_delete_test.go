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

// TestCrossVersionV0431Chain_DeleteRefusesTheRemovedLayout pins the format
// floor (#3166) and #3167 on delete, over the chain v0.43.1 stored for
// s3://b//archives, every version of it under /archives/uploads/<id>/,
// manifest and all. #2141's delete read such a chain, refused the delete of
// a version the next one builds on, or of one copied to
// archives/uploads/<id>/, and deleted the newest whole. Each is refused now
// with the one message, as the delete of any upload a release before v0.58.0
// wrote is: a version read at archives/uploads/<id>/ by the floor, and one
// stored only under /archives/uploads/, which no release since reads, as
// what a LIST of one key of its root there finds (#3167). The bucket is left
// as it was. The bucket is versioned, which the emulator needed before
// v0.136.0 to keep "/k" and "k" apart (#2142).
func TestCrossVersionV0431Chain_DeleteRefusesTheRemovedLayout(t *testing.T) {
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

			target := parent
			switch tc {
			case "copy":
				rooted := "/" + fixturePrefix + "/uploads/" + parent + "/"
				for _, k := range listKeys(t, bucket, rooted) {
					copyObject(t, c, bucket, k, fixturePrefix+"/uploads/"+parent+"/"+strings.TrimPrefix(k, rooted))
				}
			case "newest":
				target = head
			}
			before := listKeys(t, bucket, "")
			out := runRefused(t, "delete", url(target), "--region", "us-east-1", "--yes")
			if tc != "copy" {
				assertRemovedLayoutRefusal(t, out, "s3://"+bucket+"/"+removedRoot("rooted-chain", target))
			}
			if after := listKeys(t, bucket, ""); strings.Join(after, "\n") != strings.Join(before, "\n") {
				t.Errorf("the refused delete changed the bucket:\nbefore %q\nafter  %q", before, after)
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
