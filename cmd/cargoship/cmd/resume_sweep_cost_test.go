package cmd

import (
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"

	"github.com/scttfrdmn/cargoship/pkg/pipeline"
)

// TestMinimumDurationDeleted: only a class with a minimum storage duration,
// of which the sweep deleted something (#2043 review M1), or deleteReplaced
// did (#2049), is booked, the two added.
func TestMinimumDurationDeleted(t *testing.T) {
	for _, tc := range []struct {
		name   string
		result *pipeline.Result
		want   map[types.StorageClass]pipeline.ClassTotal
	}{
		{"no result", nil, nil},
		{"nothing swept", &pipeline.Result{}, nil},
		{"STANDARD has no minimum", &pipeline.Result{Swept: pipeline.SweepTotal{
			ByClass: map[types.StorageClass]pipeline.ClassTotal{types.StorageClassStandard: {Bytes: 10, Objects: 1}}}}, nil},
		{"each class with a minimum", &pipeline.Result{Swept: pipeline.SweepTotal{
			ByClass: map[types.StorageClass]pipeline.ClassTotal{
				types.StorageClassStandard:    {Bytes: 10, Objects: 1},
				types.StorageClassGlacierIr:   {Bytes: 400, Objects: 2},
				types.StorageClassStandardIa:  {Bytes: 30, Objects: 1},
				types.StorageClassDeepArchive: {},
			}}}, map[types.StorageClass]pipeline.ClassTotal{
			types.StorageClassGlacierIr:  {Bytes: 400, Objects: 2},
			types.StorageClassStandardIa: {Bytes: 30, Objects: 1},
		}},
		// #2110 item 3: what S3 stores of them too, and whether that is an
		// estimate, which recordResumeCost closes of a measured class.
		{"what the resume replaced, added to what it swept", &pipeline.Result{
			Swept: pipeline.SweepTotal{ByClass: map[types.StorageClass]pipeline.ClassTotal{
				types.StorageClassGlacierIr: {Bytes: 400, Stored: 400, Objects: 2}}},
			ReplacedDeleted: map[types.StorageClass]pipeline.ClassTotal{
				types.StorageClassGlacierIr: {Bytes: 4096, Stored: 200, Objects: 1},
				types.StorageClassGlacier:   {Bytes: 50, Stored: 50, Objects: 1, Estimated: true},
				types.StorageClassStandard:  {Bytes: 70, Stored: 70, Objects: 1},
			}}, map[types.StorageClass]pipeline.ClassTotal{
			types.StorageClassGlacierIr: {Bytes: 4496, Stored: 600, Objects: 3},
			types.StorageClassGlacier:   {Bytes: 50, Stored: 50, Objects: 1, Estimated: true},
		}},
		{"only what the resume replaced", &pipeline.Result{ReplacedDeleted: map[types.StorageClass]pipeline.ClassTotal{
			types.StorageClassDeepArchive: {Bytes: 9, Objects: 1}}}, map[types.StorageClass]pipeline.ClassTotal{
			types.StorageClassDeepArchive: {Bytes: 9, Objects: 1}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, minimumDurationDeleted(tc.result))
		})
	}
}
