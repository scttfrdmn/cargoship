package manifest

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"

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

// MayPredateV051UploadID reports whether a release before v0.51.0 may have
// made upload ID id: whether id isn't shaped as NewUploadID makes one, a UTC
// date, a "-", and 16 lowercase hex digits. Every release before v0.51.0 made
// one with 8 (#1436), and a resume keeps the ID its upload was made with (#2988
// review, round 4). Only a release before v0.51.0 began an upload that has
// objects under /p/uploads/<id>/: one before v0.44.0 for s3://b//p, a
// v0.44.0-v0.44.1 `create upload --prefix /p` or `ghostship run SRC s3://b//p`,
// each resumed there until v0.51.1.
//
// It can't tell an ID given by hand (round 5). A release before v0.51.0 began
// an upload under the ID it was given: `create upload --resume --upload-id ID`
// with no saved progress started a fresh upload under ID, and a library
// caller could set Config.UploadID. An ID so given in another shape is taken
// for one an earlier release made, but one given in this shape is taken for
// one a release since v0.51.0 made, and so an upload begun so under /p is
// deleted, as v0.55.0 deleted it, unless a version or its partial manifest
// says otherwise.
func MayPredateV051UploadID(id string) bool {
	date, random, ok := strings.Cut(id, "-")
	if !ok || len(date) != len("20060102") || len(random) != 2*uploadIDRandomBytes {
		return true
	}
	if _, err := time.Parse("20060102", date); err != nil {
		return true
	}
	for _, r := range random {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			return true
		}
	}
	return false
}

// RefuseUsedUploadID returns an error if any object is stored under upload ID
// id at bucket/prefix, in the current or the legacy uploads location (#1436).
//
// A new upload writes everything under uploads/<id>/, and S3 overwrites
// without asking. One that drew an earlier upload's ID replaced its chunks and
// manifest and orphaned the rest, and both runs reported success. One LIST of
// at most one key per location rules that out before anything is written. It
// needs s3:ListBucket on the prefix, which a fleet writer is granted.
//
// An identity that may not list the prefix (AccessDenied), such as a
// write-only agent that diffs against its local manifest cache, can't be
// checked, and the check passes without a word, as #657 keeps such an agent's
// healthy cycles quiet. CreateOnly's conditional manifest write still refuses
// to replace a manifest, and a 64-bit ID makes the collision itself
// negligible. Any other error refuses the upload.
func RefuseUsedUploadID(ctx context.Context, client s3.ListObjectsV2APIClient, bucket, prefix, id string) error {
	for _, base := range UploadsPrefixes(prefix) {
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
	}
	return nil
}
