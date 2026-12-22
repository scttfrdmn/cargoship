//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
)

// TestCrossVersionRootedSlashSync_IsWhatV0431Stored pins the fixture #2545
// rests on: v0.43.1's sync to s3://b//archives/, typed with the trailing
// slash, recorded the prefix "/archives/" and stored every object of each
// version under /archives//uploads/<id>/. That sync found none of its own
// versions there, so each of its three is a full version of a dataset of its
// own, and none builds on another.
func TestCrossVersionRootedSlashSync_IsWhatV0431Stored(t *testing.T) {
	dir := filepath.Join(archivesDir, "v0.43.1", "rooted-slash-sync")
	fm := loadFixtureManifest(t, dir)
	if fm.Prefix != "/archives/" || fm.KeyPrefix != "/archives//" || len(fm.UploadIDs) != 3 {
		t.Fatalf("the fixture records the prefix %q, the key prefix %q and uploads %v", fm.Prefix, fm.KeyPrefix, fm.UploadIDs)
	}
	bucket := "slash-v0-43-1-stored"
	if err := createBucket(substrateURL, bucket); err != nil {
		t.Fatalf("create bucket: %v", err)
	}
	restoreObjectTree(t, bucket, dir)
	c := fixtureS3Client()
	for _, k := range listKeys(t, bucket, "") {
		if !strings.HasPrefix(k, "/archives//uploads/") {
			t.Errorf("v0.43.1 stored %s, outside /archives//uploads/", k)
		}
	}
	for _, id := range fm.UploadIDs {
		if prev := previousOf(t, c, bucket, "/archives//uploads/"+id+"/manifest.json.gz"); prev != "" {
			t.Errorf("upload %s builds on %s", id, prev)
		}
	}
}

// TestCrossVersionRootedSlashSync_Delete pins #2545's delete on what v0.43.1's
// sync stored for s3://b//archives/: three uploads, every object of each under
// /archives//uploads/<id>/. The bucket is versioned, which the emulator needed
// before v0.136.0 to keep "/k" and "k" apart (#2142); it keeps them apart in
// any bucket now, as S3 does. delete read the manifest only under
// archives/uploads/<id>/ and /archives/uploads/<id>/, so it said none was
// stored, and deleted nothing.
//
// The delete of one, by the URL every release since v0.44.0 prints and by
// the one typed for the sync, deletes every object under its root and none
// of the others', which still verify.
func TestCrossVersionRootedSlashSync_Delete(t *testing.T) {
	dir := filepath.Join(archivesDir, "v0.43.1", "rooted-slash-sync")
	fm := loadFixtureManifest(t, dir)
	for i, url := range []func(bucket, id string) string{
		func(bucket, id string) string { return fmt.Sprintf("s3://%s/%s/uploads/%s", bucket, fixturePrefix, id) },
		func(bucket, id string) string { return fmt.Sprintf("s3://%s/%s/uploads/%s", bucket, fm.Prefix, id) },
	} {
		t.Run([]string{"by the URL a release prints", "by the URL as typed"}[i], func(t *testing.T) {
			bucket := fmt.Sprintf("delete-v0-43-1-rooted-slash-%d", i)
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
			gone := fm.UploadIDs[i]
			root := fm.Prefix + "/uploads/" + gone + "/"
			var kept []string
			for _, k := range listKeys(t, bucket, "") {
				if !strings.HasPrefix(k, root) {
					kept = append(kept, k)
				}
			}

			out := runCargoship(t, "delete", url(bucket, gone), "--region", "us-east-1", "--yes")
			if left := listKeys(t, bucket, root); len(left) > 0 {
				t.Errorf("the delete of %s left %q:\n%s", gone, left, out)
			}
			if after := listKeys(t, bucket, ""); !slices.Equal(after, kept) {
				t.Errorf("the delete of %s changed the other uploads' keys:\nwant %q\ngot  %q", gone, kept, after)
			}
			for _, id := range fm.UploadIDs {
				if id != gone {
					runCargoship(t, "verify", url(bucket, id), "--deep", "--region", "us-east-1")
				}
			}
		})
	}
}
