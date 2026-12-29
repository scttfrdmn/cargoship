package cmd

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"

	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
)

// TestDeleteDryRun_MarksWhatItLeavesSoTheAdviceStops pins the #2988 review,
// round 4, 3. The advice on a left reservation stopped only at a line the
// dry run marked ⚠️, and the lines that say what it leaves unlisted,
// unlooked at, undeleted or open, such as "Not listed: … one open there
// isn't aborted; S3 bills its parts until it is", were marked with nothing:
// a user who followed the advice deleted, and released the reservation,
// while that multipart upload's parts stayed billed and counted by nothing.
// Each such line is marked ⚠️ now, and the advice stops at any line marked
// so but its header.
func TestDeleteDryRun_MarksWhatItLeavesSoTheAdviceStops(t *testing.T) {
	var lines []string
	add := func(s string) { lines = append(lines, strings.Split(strings.TrimRight(s, "\n"), "\n")[0]) }
	var w bytes.Buffer
	mpuPlaces{bucket: "b", prefix: "x//y", uploadID: "u", skipped: []string{"x/y/uploads/u/"}}.notListed(&w)
	add(w.String())
	w.Reset()
	printKeptOpen(&w, "b", []string{"x/y/uploads/u/"}, []types.MultipartUpload{{Key: aws.String("x/y/uploads/u/files/a"),
		UploadId: aws.String("m1"), Initiated: aws.Time(time.Now())}})
	add(w.String())
	add(cleanedNotLookedAt("b", "x//y", "x/y/uploads/u/", "it can't be listed"))
	w.Reset()
	printDeleteKeptRooted(&w, "b", []string{"uploads/v/shard-0/chunk-0.tar.zst"}, func(string) string { return "uploads/v/" })
	add(w.String())
	w.Reset()
	printKeptUnderCleanedRoot(&w, "b", []string{"x/y/uploads/u/files/a"}, "u")
	add(w.String())
	for _, l := range lines {
		assert.True(t, strings.HasPrefix(l, "⚠️ Not "), "unmarked: %q", l)
	}

	r := cost.GateReservation{UploadID: "up-1", ID: "r1", Project: "p", Location: "s3://b/p"}
	for _, text := range []string{cost.DeleteWaysText(r, true), cost.DeleteWaysText(r, false)} {
		assert.Contains(t, text, "If it prints any line marked ⚠️ but its `Will delete` line, such as `⚠️ Not looked at:` "+
			"or `⚠️ Not listed:`, stop, and don't delete")
	}
}
