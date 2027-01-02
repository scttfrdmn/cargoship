package cmd

import (
	"bytes"
	"strings"
	"testing"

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
	printDeleteKeptRooted(&w, "b", []string{"uploads/v/shard-0/chunk-0.tar.zst"}, func(string) string { return "uploads/v/" })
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
// review, round 5, 2. A Kept: line of what other uploads name, which their
// records count, isn't marked ⚠️, and the advice says so. (The Kept: lines of
// the keys an earlier release read or stored the upload's objects at went
// with those keys in v0.58.0, #3168.)
func TestDeleteDryRun_MarksAKeptLineOfWhatMayBeTheUploads(t *testing.T) {
	out := captureStdout(t, func() { printKept("u", []string{"x/uploads/u/files/a"}, []string{"v"}) })
	assert.True(t, strings.HasPrefix(out, "   Kept:             1 object(s) under uploads/u/ that other uploads name (v)"),
		"what other uploads name, and count, isn't marked: %q", out)

	r := cost.GateReservation{UploadID: "up-1", ID: "r1", Project: "p", Location: "s3://b/p"}
	assert.Contains(t, cost.DeleteWaysText(r, true), "A `Kept:` line it doesn't mark keeps what other uploads name, "+
		"which their records count.")
}
