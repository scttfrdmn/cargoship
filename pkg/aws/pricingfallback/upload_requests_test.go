package pricingfallback

import (
	"testing"

	"github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// TestRequestsToUpload (#1528): an object under 16 MiB is one PutObject; a
// larger one is a multipart upload, a create, a part per 64 MiB and a
// complete. DEEP_ARCHIVE bills the create and the parts apart.
func TestRequestsToUpload(t *testing.T) {
	const mib = 1 << 20
	tests := []struct {
		name    string
		class   config.StorageClass
		objects int64
		avg     float64
		want    UploadRequests
	}{
		{"none", config.StorageClassStandard, 0, 400 * mib, UploadRequests{}},
		{"a small object", config.StorageClassStandard, 1, 1 * mib, UploadRequests{Puts: 1}},
		{"just under the threshold", config.StorageClassStandard, 1, 16*mib - 1, UploadRequests{Puts: 1}},
		{"at the threshold: one part", config.StorageClassStandard, 1, 16 * mib, UploadRequests{Puts: 3}},
		{"one part exactly", config.StorageClassStandard, 1, 64 * mib, UploadRequests{Puts: 3}},
		{"just over one part", config.StorageClassStandard, 1, 64*mib + 1, UploadRequests{Puts: 4}},
		{"400 MiB: seven parts", config.StorageClassStandardIA, 1, 400 * mib, UploadRequests{Puts: 9}},
		{"ten of them", config.StorageClassStandard, 10, 400 * mib, UploadRequests{Puts: 90}},
		{"GLACIER: parts as PUTs", config.StorageClassGlacier, 1, 400 * mib, UploadRequests{Puts: 9}},
		{"DEEP_ARCHIVE: the complete a PUT, the create and parts apart", config.StorageClassDeepArchive, 1, 400 * mib,
			UploadRequests{Puts: 1, Parts: 8}},
		{"DEEP_ARCHIVE, small", config.StorageClassDeepArchive, 5, 1 * mib, UploadRequests{Puts: 5}},
	}
	for _, tt := range tests {
		got := RequestsToUpload(tt.class, tt.objects, tt.avg)
		if got != tt.want {
			t.Errorf("%s: %+v, want %+v", tt.name, got, tt.want)
		}
		if got.Total() != tt.want.Puts+tt.want.Parts {
			t.Errorf("%s: Total %v", tt.name, got.Total())
		}
	}
	if got := (UploadRequests{Puts: 1, Parts: 2}).Plus(UploadRequests{Puts: 3, Parts: 4}); got != (UploadRequests{Puts: 4, Parts: 6}) {
		t.Errorf("Plus: %+v", got)
	}
}

// TestPartRequestPrice: DEEP_ARCHIVE's create and UploadPart are a tenth of
// its PUT (Requests-GDA-Tier1, recorded 2026-12-03); every other class bills
// them as PUTs.
func TestPartRequestPrice(t *testing.T) {
	for _, class := range allClasses() {
		want := PutRequestPrice(class)
		if class == config.StorageClassDeepArchive {
			want = 0.005
		}
		if got := PartRequestPrice(class); got != want {
			t.Errorf("%s: %v, want %v", class, got, want)
		}
		if got := RequestPrice(VerbPart, class); got != want {
			t.Errorf("RequestPrice(%s, %s) = %v, want %v", VerbPart, class, got, want)
		}
		if SeparatePartPrice(class) != (class == config.StorageClassDeepArchive) {
			t.Errorf("%s: SeparatePartPrice %v", class, SeparatePartPrice(class))
		}
	}
}
