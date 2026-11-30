package s3

import (
	"context"
	"errors"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
)

func TestParseRestoreTier(t *testing.T) {
	tests := []struct {
		in   string
		want RestoreTier
		bad  bool
	}{
		{"", DefaultRestoreTier, false},
		{"expedited", RestoreTierExpedited, false},
		{"Expedited", RestoreTierExpedited, false},
		{"STANDARD", RestoreTierStandard, false},
		{" bulk ", RestoreTierBulk, false},
		{"fast", "", true},
		{"expedite", "", true},
	}
	for _, tt := range tests {
		got, err := ParseRestoreTier(tt.in)
		if tt.bad {
			if !errors.Is(err, ErrUnknownRestoreTier) {
				t.Errorf("ParseRestoreTier(%q) err = %v, want ErrUnknownRestoreTier", tt.in, err)
			}
			continue
		}
		if err != nil || got != tt.want {
			t.Errorf("ParseRestoreTier(%q) = %q, %v; want %q", tt.in, got, err, tt.want)
		}
	}
}

// TestExpeditedDeepArchiveRefused pins #998: S3 has no Expedited retrieval from
// DEEP_ARCHIVE, so the tier is refused before any RestoreObject is sent, while
// a GLACIER-only set or another tier goes ahead.
func TestExpeditedDeepArchiveRefused(t *testing.T) {
	frozen := func(class s3types.StorageClass) *s3.HeadObjectOutput {
		return &s3.HeadObjectOutput{StorageClass: class, ContentLength: aws.Int64(1 << 20)}
	}
	tests := []struct {
		name    string
		heads   map[string]*s3.HeadObjectOutput
		tier    RestoreTier
		refused bool
	}{
		{"expedited, one chunk in DEEP_ARCHIVE", map[string]*s3.HeadObjectOutput{
			"a": frozen(s3types.StorageClassGlacier), "b": frozen(s3types.StorageClassDeepArchive)}, RestoreTierExpedited, true},
		{"expedited, GLACIER only", map[string]*s3.HeadObjectOutput{
			"a": frozen(s3types.StorageClassGlacier)}, RestoreTierExpedited, false},
		{"standard, DEEP_ARCHIVE", map[string]*s3.HeadObjectOutput{
			"b": frozen(s3types.StorageClassDeepArchive)}, RestoreTierStandard, false},
		{"bulk, DEEP_ARCHIVE", map[string]*s3.HeadObjectOutput{
			"b": frozen(s3types.StorageClassDeepArchive)}, RestoreTierBulk, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := &mockGlacierClient{heads: tt.heads}
			gr := NewGlacierRestorer(client, 0)
			keys := make([]string, 0, len(tt.heads))
			for k := range tt.heads {
				keys = append(keys, k)
			}
			report, err := gr.Check(context.Background(), "bkt", keys, tt.tier)
			if err != nil {
				t.Fatal(err)
			}
			checkErr := report.CheckTier(tt.tier)
			reqErr := gr.RequestRestore(context.Background(), "bkt", report, tt.tier)
			if tt.refused {
				if !errors.Is(checkErr, ErrTierUnsupported) || !errors.Is(reqErr, ErrTierUnsupported) {
					t.Fatalf("CheckTier = %v, RequestRestore = %v; want ErrTierUnsupported from both", checkErr, reqErr)
				}
				if len(client.restored) != 0 {
					t.Fatalf("%d RestoreObject sent; a refused tier must send none", len(client.restored))
				}
				return
			}
			if checkErr != nil || reqErr != nil {
				t.Fatalf("CheckTier = %v, RequestRestore = %v; want both nil", checkErr, reqErr)
			}
			if len(client.restored) != len(tt.heads) {
				t.Fatalf("%d RestoreObject sent, want %d", len(client.restored), len(tt.heads))
			}
		})
	}
}
