//go:build integration

package cmd

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// moveUpload moves every object of upload id from under prefix from to
// under prefix to, as an operator moving it outside CargoShip would. It
// copies in the second after the upload was recorded, by S3's clock: S3
// lists LastModified to the second, and a copy in the same second as the
// record can't be told from one made by S3 Replication, which keeps the
// LastModified of what it copies, so reconcile books no move of it
// (replica, #1979 review, round 3). The record is dated by this machine's
// clock, which S3's can fall behind (#2604).
func (e *uploadEmulator) moveUpload(t *testing.T, from, to, id string) {
	t.Helper()
	newS3Clock(t).past(t, time.Now())
	root := from + "/uploads/" + id + "/"
	var moved []string
	for _, k := range e.keys(t, from) {
		rest, ok := strings.CutPrefix(k, root)
		if !ok {
			continue
		}
		_, err := e.s3.CopyObject(context.Background(), &s3.CopyObjectInput{
			Bucket:     aws.String(e.bucket),
			CopySource: aws.String(e.bucket + "/" + k),
			Key:        aws.String(to + "/uploads/" + id + "/" + rest),
		})
		require.NoError(t, err)
		moved = append(moved, k)
	}
	require.NotEmpty(t, moved, "upload %s under %s", id, from)
	e.deleteKeys(t, moved...)
}

// TestBudgetReconcile_AScopedRunSeesAnUploadMovedToAnotherProjectsLocation
// is the #1969 review's round-4 N1, end to end: project p's upload is moved
// outside CargoShip from p's location to q's, where only q's entries are
// recorded. `budget reconcile p` lists q's location too, so p's entry is
// moved, not gone, and `budget reconcile q --adopt` doesn't adopt p's
// upload: the spend stays in p. Before, p's run listed p's location alone
// and closed the entry as gone, and q's run then adopted the upload into q.
// `budget reconcile p --adopt` closes p's entry and adopts the upload into
// p where it is now, in one run, as S3 bills a move (#1979), whether the
// entry counts what is there or less; before, it left the entry open when it
// did, and adopted the data beside it when it didn't, for p's next run to
// close.
func TestBudgetReconcile_AScopedRunSeesAnUploadMovedToAnotherProjectsLocation(t *testing.T) {
	e := newUploadEmulator(t)
	useBudgetStore(t)
	t.Setenv("AWS_ENDPOINT_URL_PRICING", "http://127.0.0.1:1") // the table's prices
	src := writeSourceTree(t, map[string]string{"a.txt": strings.Repeat("a", 64<<10)})
	from, to := "s3://"+e.bucket+"/lp", "s3://"+e.bucket+"/mq"
	projectsOf := func(id string) map[string]string {
		t.Helper()
		out := map[string]string{}
		for _, entry := range accrualEntryOf(t, id) {
			if _, closed := entry.ClosedAt(); !closed {
				out[entry.Location] = entry.Project
			}
		}
		return out
	}

	t.Run("counting what is there", func(t *testing.T) {
		mine := e.uploadedIDWith(t, src, "lp", "--project", "p")
		e.uploadedIDWith(t, src, "mq", "--project", "q")
		e.moveUpload(t, "lp", "mq", mine)

		out, err := reconcileCLI(t, "p", "--apply")
		require.NoError(t, err, out)
		assert.Contains(t, out, "moved")
		assert.Contains(t, out, to, "q's location is listed")
		assert.Contains(t, out, `budget reconcile "p" --adopt closes it and adopts the data there`)
		out, err = reconcileCLI(t, "q", "--adopt", "--apply")
		require.NoError(t, err, out)
		assert.Equal(t, map[string]string{from: "p"}, projectsOf(mine), "open, in p, where it is recorded")

		out, err = reconcileCLI(t, "p", "--adopt", "--apply")
		require.NoError(t, err, out)
		assert.Contains(t, out, "moved_closed")
		assert.Contains(t, out, "moved_opened")
		assert.Equal(t, map[string]string{to: "p"}, projectsOf(mine), "moved: in p, where it is now")
	})

	t.Run("more than it counts", func(t *testing.T) {
		mine := e.uploadedIDWith(t, src, "lp", "--project", "p")
		e.moveUpload(t, "lp", "mq", mine)
		_, err := e.s3.PutObject(context.Background(), &s3.PutObjectInput{
			Bucket: aws.String(e.bucket), Key: aws.String("mq/uploads/" + mine + "/extra.bin"), Body: bytes.NewReader(make([]byte, 4096)),
		})
		require.NoError(t, err)

		out, err := reconcileCLI(t, "q", "--adopt", "--apply")
		require.NoError(t, err, out)
		assert.Contains(t, out, `budget reconcile "p" --adopt`, "q's run names the run that adopts it")
		assert.Equal(t, map[string]string{from: "p"}, projectsOf(mine), "q adopts none of it")

		out, err = reconcileCLI(t, "p", "--adopt", "--apply")
		require.NoError(t, err, out)
		assert.Equal(t, map[string]string{to: "p"}, projectsOf(mine), "the stale entry closed and the data adopted in one run; the spend stays in p")
	})
}
