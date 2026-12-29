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
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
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
		assert.Contains(t, text, "If it prints any line marked ⚠️ but its `Will delete` line, such as `⚠️ Not looked at:`, "+
			"`⚠️ Not listed:` or `⚠️ Kept:`, stop, and don't delete")
	}
}

// TestDeleteDryRun_MarksAKeptLineOfWhatMayBeTheUploads pins the #2988
// review, round 5, 2. The Kept: lines of what delete keeps because it may be
// another upload's, or another dataset's, as at the keys an earlier release
// read or stored the upload's objects at, were marked with nothing, though
// what they keep may be the upload's own: a user who followed the advice
// deleted, and released the reservation, while those objects stayed billed
// and counted by nothing. Each is marked ⚠️ now, as is a resume's line of
// the copies from before v0.44.0 it kept. A Kept: line of what other uploads
// name, which their records count, isn't, and the advice says so.
func TestDeleteDryRun_MarksAKeptLineOfWhatMayBeTheUploads(t *testing.T) {
	var w bytes.Buffer
	printKeptPriors(&w, []string{"x/uploads/u/shard-0/chunk-0.tar.zst"})
	_ = printKeptMergedFiles(&w, "b", "x", []string{"x/uploads/v1/files/a"}, func(string) bool { return true })
	printCleanedCopies(&w, "b", map[string]bool{"x/y/uploads/u/files/wp/uploads/a": true, "x/y/uploads/u/files/b": false},
		nil, []string{"x/y/uploads/u/files/wp/uploads/a", "x/y/uploads/u/files/b"}, "it", "u")
	const root = "x/y/uploads/V/"
	nested, held, shaped := root+"files/wp/uploads/2024/a.txt", root+"files/b.txt", root+"shard-0/chunk-0.tar.zst"
	_ = printKeptUnderCleanedRoots(&w, "b", []string{root}, []string{nested, held, shaped},
		map[string]bool{nested: true, shaped: true}, nil)
	printLegacyKept(&w, pipeline.LegacyKept{Objects: 1, Bytes: 1})
	var marked int
	for _, l := range strings.Split(w.String(), "\n") {
		if strings.Contains(l, "Kept") {
			marked++
			assert.True(t, strings.HasPrefix(l, "⚠️ Kept"), "unmarked: %q", l)
		}
	}
	assert.Equal(t, 8, marked, "each printer's line:\n%s", w.String())

	w.Reset()
	printKeptAt(&w, "b", "x/y/uploads/u/files/", []string{"x/y/uploads/u/files/a"}, []string{"v"})
	assert.True(t, strings.HasPrefix(w.String(), "   Kept:             1 object(s) under s3://b/x/y/uploads/u/files/ that "+
		"other uploads name (v)"), "what other uploads name, and count, isn't marked: %q", w.String())

	r := cost.GateReservation{UploadID: "up-1", ID: "r1", Project: "p", Location: "s3://b/p"}
	assert.Contains(t, cost.DeleteWaysText(r, true), "A `Kept:` line it doesn't mark keeps what other uploads name, "+
		"which their records count.")
}
