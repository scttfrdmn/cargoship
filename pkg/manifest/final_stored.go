package manifest

import (
	"context"
	"fmt"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

// StoredFinalManifest HEADs every key a final manifest of upload uploadID
// under prefix may have (ManifestObjectKeys: plaintext and encrypted,
// compressed and not, at the current location and the legacy one), and
// returns the key of the first one stored, "" when S3 answers that none is.
// A HEAD that fails or is refused can't tell, as S3 refuses one of a missing
// key to a role without s3:ListBucket (HeadUntoldRemedy): it returns that
// key and the HEAD's error.
//
// It is the rule every delete of what a run of an upload stored under the
// upload's own uploads/<id>/ keeps (#3137): it deletes nothing unless
// StoredFinalManifest returns "" and nil. Two runs of one upload store at
// the same keys, so a final manifest another run of the upload wrote, from
// this host or another, names objects at this run's keys. #3155 review,
// round 2: it checks the keys a resume's check of a completed upload checks
// (refuseCompletedResume), so a cleanup, a refusal and a resume agree; it
// checked only the compressed names at the current location.
func StoredFinalManifest(ctx context.Context, client s3.HeadObjectAPIClient, bucket, prefix, uploadID string) (string, error) {
	for _, key := range ManifestObjectKeys(prefix, uploadID) {
		_, err := client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)})
		switch {
		case err == nil:
			return key, nil
		case !isNotFound(err):
			return key, err
		}
	}
	return "", nil
}

// HeadUntoldRemedy is what lets a HEAD in bucket that failed with err, and
// so couldn't tell whether its object is stored, tell (#3155 review), said
// to follow "…: " and to come before "; then …":
//   - a refusal (403): s3:GetObject and s3:ListBucket on the bucket. Without
//     s3:GetObject, or with a bucket policy that denies it, S3 refuses every
//     HEAD; without s3:ListBucket, it refuses one of a missing key. Round 2:
//     it named s3:ListBucket alone, so a role that had it was told to grant
//     it again.
//   - a failure in passing (passingFailure: a 5xx, a throttle, a timeout, no
//     answer): waiting until S3 answers.
//   - any other answer, which S3 gives the same HEAD each time: fixing what
//     err says first, as waiting changes nothing.
func HeadUntoldRemedy(bucket string, err error) string {
	switch {
	case isAccessDenied(err):
		return fmt.Sprintf("S3 refuses a HEAD with 403 to a role without s3:GetObject on the bucket, or one a bucket "+
			"policy denies it, and a HEAD of a missing key to one without s3:ListBucket, so grant s3:GetObject and "+
			"s3:ListBucket on bucket %s, or run from a role that has them", bucket)
	case passingFailure(err):
		return "wait until S3 answers such a HEAD"
	}
	return "S3 gives such a HEAD the same answer each time, so fix what it says first"
}
