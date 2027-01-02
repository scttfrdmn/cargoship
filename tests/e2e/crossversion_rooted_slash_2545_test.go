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

// TestCrossVersionV0431SlashSync_IsWhatItStored pins the fixture #2545
// rests on: v0.43.1's sync to s3://b//archives/, typed with the trailing
// slash, recorded the prefix "/archives/" and stored every object of each
// version under /archives//uploads/<id>/. That sync found none of its own
// versions there, so each of its three is a full version of a dataset of its
// own, and none builds on another.
func TestCrossVersionV0431SlashSync_IsWhatItStored(t *testing.T) {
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

// TestCrossVersionV0431SlashSync_DeleteRefusesTheRemovedLayout pins the
// format floor (#3166) and #3167 on delete, over what v0.43.1's sync stored
// for s3://b//archives/: three uploads, every object of each under
// /archives//uploads/<id>/. #2545's delete read such an upload by the URL
// every release since v0.44.0 prints and by the one typed for the sync. No
// release since v0.58.0 reads it there: both find it with a LIST of one key
// of its root in that tree, and refuse it with the one message, naming it,
// and the bucket is left as it was. The bucket is versioned, which the
// emulator needed before v0.136.0 to keep "/k" and "k" apart (#2142).
func TestCrossVersionV0431SlashSync_DeleteRefusesTheRemovedLayout(t *testing.T) {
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
			before := listKeys(t, bucket, "")
			out := runRefused(t, "delete", url(bucket, fm.UploadIDs[i]), "--region", "us-east-1", "--yes")
			assertRemovedLayoutRefusal(t, out, "s3://"+bucket+"/"+removedRoot("rooted-slash-sync", fm.UploadIDs[i]))
			if after := listKeys(t, bucket, ""); !slices.Equal(after, before) {
				t.Errorf("the refused delete changed the bucket:\nbefore %q\nafter  %q", before, after)
			}
		})
	}
}
