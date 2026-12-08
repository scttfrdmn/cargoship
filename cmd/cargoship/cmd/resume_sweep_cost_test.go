package cmd

import (
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"

	"github.com/scttfrdmn/cargoship/pkg/pipeline"
)

// TestMinimumDurationSwept: only a class with a minimum storage duration,
// of which the sweep deleted something, is booked (#2043 review M1).
func TestMinimumDurationSwept(t *testing.T) {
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
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, minimumDurationSwept(tc.result))
		})
	}
}
