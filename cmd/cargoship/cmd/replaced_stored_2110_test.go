package cmd

import (
	"context"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
)

// TestRecordResumeCost_ClosesWhatS3StoresOfWhatItDeleted pins #2110 item 3,
// with #2094 review's Low. A resume's record counts what it deleted from a
// class with a minimum storage duration with the upload, and a deletion
// closes it, with the rest of the class's minimum (#2043 review M1, #2049).
// It added what deleteReplaced deleted to a measured class at its files'
// bytes, and closed those: a chunk S3 stores 200 B of was closed, and
// charged early deletion, at 4096 B. What S3 stores of it is closed now
// (ClassTotal.Stored). Where that is an estimate, the class is recorded raw,
// as #1702 records an upload whose stored bytes aren't known, and closed so.
// A class that only what it deleted is in is measured by it.
func TestRecordResumeCost_ClosesWhatS3StoresOfWhatItDeleted(t *testing.T) {
	for _, tc := range []struct {
		name     string
		replaced map[types.StorageClass]pipeline.ClassTotal
		class    cargoconfig.StorageClass // the entry checked
		entry    []int64                  // its raw bytes, stored bytes and objects
		closed   []int64                  // its close's bytes, and the bytes and objects it leaves
	}{
		{"a measured class", map[types.StorageClass]pipeline.ClassTotal{
			types.StorageClassGlacierIr: {Bytes: 4096, Stored: 200, Objects: 1}},
			cargoconfig.StorageClassGlacierIR, []int64{4396, 400, 3}, []int64{200, 200, 2}},
		{"a measured class, and what it deleted at an estimate", map[types.StorageClass]pipeline.ClassTotal{
			types.StorageClassGlacierIr: {Bytes: 4096, Stored: 4096, Objects: 1, Estimated: true}},
			cargoconfig.StorageClassGlacierIR, []int64{4396, 0, 3}, []int64{4096, 300, 2}},
		{"a class only what it deleted is in", map[types.StorageClass]pipeline.ClassTotal{
			types.StorageClassDeepArchive: {Bytes: 4096, Stored: 200, Objects: 1}},
			cargoconfig.StorageClassDeepArchive, []int64{4096, 200, 1}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reconcileStore(t)
			var warn strings.Builder
			recordResumeCost(context.Background(), &warn, nil, completedCost{projectID: "p", storageClass: "GLACIER_IR",
				region: "us-east-1", uploadID: "up-r", bytes: 300, stored: 200, objects: 2, location: "s3://b/p"},
				&pipeline.Result{ReplacedDeleted: tc.replaced})
			t.Log(warn.String())
			var got []int64
			var closes [][]int64
			for _, e := range accrualEntryOf(t, "up-r") {
				if e.Class != tc.class {
					continue
				}
				got = []int64{e.RawBytes, e.StoredBytes, e.Objects}
				for _, c := range e.Closes {
					closes = append(closes, []int64{c.StoredBytes, c.RemainingBytes, c.RemainingObjects})
				}
				require.Len(t, e.Closes, 1, "its deletion closes it")
			}
			assert.Equal(t, tc.entry, got, "the entry: raw, what S3 stores, objects")
			if tc.closed != nil {
				assert.Equal(t, [][]int64{tc.closed}, closes, "the close: what it deleted, and what it leaves")
			}
		})
	}
}
