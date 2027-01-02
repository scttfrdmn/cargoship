package manifest

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/scttfrdmn/cargoship/internal/floor"
	"github.com/scttfrdmn/cargoship/internal/s3list"
)

// uploadIDRandomBytes is the random part of an upload ID: 8 bytes, 64 bits
// (#1436). Before v0.51.0 it was 4 bytes, and an agent uploading every five
// minutes under one prefix had about a 0.35% chance a year of drawing an ID it
// had already used that day. Upload IDs of either length are valid; nothing
// parses the random part.
const uploadIDRandomBytes = 8

// NewUploadID returns a new upload ID: the UTC date of now and 64 random bits
// in hex, such as 20261203-9f3a6c2e1b0d4f57.
func NewUploadID(now time.Time) (string, error) {
	b := make([]byte, uploadIDRandomBytes)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("generate upload ID: %w", err)
	}
	return now.UTC().Format("20060102") + "-" + hex.EncodeToString(b), nil
}

// RefuseUsedUploadID returns an error if any object is stored under upload ID
// id at bucket/prefix (#1436).
//
// A new upload writes everything under uploads/<id>/, and S3 overwrites
// without asking. One that drew an earlier upload's ID replaced its chunks and
// manifest and orphaned the rest, and both runs reported success. One LIST of
// at most one key rules that out before anything is written. It
// needs s3:ListBucket on the prefix, which a fleet writer is granted.
//
// #3167: an upload a release before v0.58.0 stored under id where no release
// since reads one holds the ID too, and is refused as the format floor
// refuses what such a release wrote, not taken for absent: in a pre-floor
// tree (PreFloorTrees), or, #3251 delta review, under another spelling of
// the prefix, as such a release wrote under whichever spelling it was given
// (OtherSpellings). It is the one look every path makes (CheckOldLayouts),
// one LIST of one key more in id's root in each, once the prefix's own is
// listed, so an UploadID a library caller gives a fresh run is proven
// unused as a resume's is.
//
// An identity that may not list the prefix (AccessDenied), such as a
// write-only agent that diffs against its local manifest cache, can't be
// checked, and the check passes without a word, as #657 keeps such an agent's
// healthy cycles quiet; the older layouts aren't looked in then. So does a
// root among those S3 denies, where the upload writes nothing: the fleet
// writer policy v0.58.0 emits grants the listing of the pre-floor trees
// (fleet.WriterIAMPolicy, #3167 review), and a sync's look at the trees
// (CheckPreFloor) warns of a policy that doesn't. CreateOnly's conditional manifest write still
// refuses to replace a manifest, and a 64-bit ID makes the collision itself
// negligible. Any other error refuses the upload.
func RefuseUsedUploadID(ctx context.Context, client s3.ListObjectsV2APIClient, bucket, prefix, id string) error {
	base := UploadsPrefix(prefix)
	out, err := s3list.ListObjectsV2(ctx, client, &s3.ListObjectsV2Input{
		Bucket: aws.String(bucket), Prefix: aws.String(base + id + "/"), MaxKeys: aws.Int32(1),
	})
	if isAccessDenied(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("check that upload ID %s is unused (list s3://%s/%s%s/): %w", id, bucket, base, id, err)
	}
	if len(out.Contents) > 0 {
		return fmt.Errorf("upload ID %s is already in use: s3://%s/%s exists; refusing to write over that upload "+
			"(a new upload draws a new ID, so run it again)", id, bucket, aws.ToString(out.Contents[0].Key))
	}
	r := CheckOldLayouts(ctx, client, bucket, prefix, id)
	switch {
	case r.Err != nil:
		return fmt.Errorf("check that upload ID %s is unused: %w", id, r.Err)
	case r.Found != nil:
		return floor.ReWay(fmt.Errorf("upload ID %s is already in use: %w", id, r.Found),
			"a new upload draws a new ID, so run it again")
	}
	return nil
}
