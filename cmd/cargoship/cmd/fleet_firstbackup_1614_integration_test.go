//go:build integration

package cmd

import (
	"context"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/require"
)

// TestFleetMonitor_ACrashLoopingFirstBackupIsStale pins #1614 item 3. A sync
// can't resume, so a first backup that crashes and restarts writes its chunks
// under a new upload each time, and never a heartbeat. Its newest object
// stayed fresh, so fleet monitor called it "first backup in progress" for as
// long as it kept crashing. A first backup restarted three times, none
// finished, is stale. Two restarts are tolerated (review round 2: the upload
// in progress is unfinished too, so a reboot and a container update left
// three uploads, and a writer still uploading was called stale).
func TestFleetMonitor_ACrashLoopingFirstBackupIsStale(t *testing.T) {
	e := newUploadEmulator(t)
	put := func(keys ...string) {
		t.Helper()
		for _, k := range keys {
			_, err := e.s3.PutObject(context.Background(), &s3.PutObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(k),
				Body: strings.NewReader("x")})
			require.NoError(t, err)
		}
	}
	url := "s3://" + e.bucket + "/nas"

	put("nas/writers/w1/uploads/u1/shard-00/chunk-0000.tar.zst", "nas/writers/w1/uploads/u2/shard-00/chunk-0000.tar.zst")
	out, err := e.monitorOnce(t, url)
	require.NoError(t, err, "a first backup restarted once (a reboot) is still in progress:\n%s", out)
	require.Contains(t, out, "first backup in progress")

	put("nas/writers/w1/uploads/u3/shard-00/chunk-0000.tar.zst")
	out, err = e.monitorOnce(t, url)
	require.NoError(t, err, "a first backup restarted twice (a reboot, then a container update) is still in progress:\n%s", out)
	require.Contains(t, out, "first backup in progress")

	put("nas/writers/w1/uploads/u4/shard-00/chunk-0000.tar.zst")
	out, err = e.monitorOnce(t, url)
	require.Error(t, err, "a first backup restarted three times, none finished, is a crash loop:\n%s", out)
	require.Contains(t, out, `msg="writer stale: no usable heartbeat"`)
	require.Contains(t, out, "started 4 times")
}
