package cmd

import (
	"slices"

	"github.com/aws/aws-sdk-go-v2/aws"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
)

// removeObjects deletes keys from f's bucket, as S3 does once it confirms a
// delete of them.
func removeObjects(f *fakeBuckets, bucket string, keys []string) {
	f.objects[bucket] = slices.DeleteFunc(f.objects[bucket], func(o s3types.Object) bool { return slices.Contains(keys, aws.ToString(o.Key)) })
}
