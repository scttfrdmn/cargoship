package s3

import (
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/s3/types"

	awsconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// TestConvertToStorageClass: each class analyze prices maps to itself.
// GLACIER_IR mapped to GLACIER, so analyze priced it at GLACIER's storage
// price, GET rate and minimum object size (#1397).
func TestConvertToStorageClass(t *testing.T) {
	for in, want := range map[types.ObjectStorageClass]awsconfig.StorageClass{
		types.ObjectStorageClassStandard:           awsconfig.StorageClassStandard,
		types.ObjectStorageClassStandardIa:         awsconfig.StorageClassStandardIA,
		types.ObjectStorageClassOnezoneIa:          awsconfig.StorageClassOneZoneIA,
		types.ObjectStorageClassIntelligentTiering: awsconfig.StorageClassIntelligentTiering,
		types.ObjectStorageClassGlacierIr:          awsconfig.StorageClassGlacierIR,
		types.ObjectStorageClassGlacier:            awsconfig.StorageClassGlacier,
		types.ObjectStorageClassDeepArchive:        awsconfig.StorageClassDeepArchive,
		types.ObjectStorageClassReducedRedundancy:  awsconfig.StorageClassStandard,
	} {
		if got := ConvertToStorageClass(in); got != want {
			t.Errorf("ConvertToStorageClass(%s) = %s, want %s", in, got, want)
		}
	}
}
