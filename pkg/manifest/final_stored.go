package manifest

import (
	"context"
	"fmt"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

// StoredFinalManifest HEADs the keys a run of upload uploadID under prefix
// stores its final manifest at, plaintext and encrypted, and returns the key
// of the one stored, "" when S3 answers that neither is. A HEAD that fails or
// is refused can't tell, as S3 refuses one of a missing key to a role
// without s3:ListBucket (HeadUntoldRemedy): it returns that key and the
// HEAD's error.
//
// It is the rule every delete of what a run of an upload stored under the
// upload's own uploads/<id>/ keeps (#3137): it deletes nothing unless
// StoredFinalManifest returns "" and nil. Two runs of one upload store at
// the same keys, so a final manifest another run of the upload wrote, from
// this host or another, names objects at this run's keys.
func StoredFinalManifest(ctx context.Context, client s3.HeadObjectAPIClient, bucket, prefix, uploadID string) (string, error) {
	for _, name := range []string{ManifestFileNameGZ, EncryptedManifestFileNameGZ} {
		key := UploadKey(prefix, uploadID, name)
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
// so couldn't tell whether its object is stored, tell (#3155 review): for a
// refusal, s3:ListBucket on the bucket, without which S3 answers 403 to a
// HEAD of a missing key; for any other failure, S3 answering it.
func HeadUntoldRemedy(bucket string, err error) string {
	if isAccessDenied(err) {
		return fmt.Sprintf("S3 answers a HEAD of a missing key with 403 to a role without s3:ListBucket on the "+
			"bucket, so grant s3:ListBucket on bucket %s, or run from a role that has it", bucket)
	}
	return "wait until S3 answers a HEAD of it"
}
