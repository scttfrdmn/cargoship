//go:build integration

package cmd

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/internal/floor"
	"github.com/scttfrdmn/cargoship/pkg/fleet"
)

// TestFleet_AV057HeartbeatIsRefused pins #3166 for the fleet's control side:
// a heartbeat a v0.57.0 agent wrote carries no format floor, so fleet status
// and fleet monitor --once refuse it, exit 1, with the floor's one message
// naming it, and without the kms:Decrypt advice an unreadable heartbeat
// otherwise gets: decrypting isn't what's wrong. The writer this build
// wrote is still listed.
func TestFleet_AV057HeartbeatIsRefused(t *testing.T) {
	e := newUploadEmulator(t)
	ctx := context.Background()
	require.NoError(t, fleet.WriteStatus(ctx, e.s3, e.bucket, "nas/writers/new", fleet.WriterStatus{
		WriterID: "new", Hostname: "host-new", UpdatedAt: time.Now(),
		Sources: []fleet.SourceStatus{{Path: "/data", OK: true}},
	}, ""))
	old := `{"writer_id":"old","hostname":"host-old","cargoship_version":"0.57.0","updated_at":"` +
		time.Now().UTC().Format(time.RFC3339) + `","sources":[{"path":"/data","ok":true}]}`
	key := fleet.StatusKey("nas/writers/old")
	_, err := e.s3.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(e.bucket), Key: aws.String(key),
		Body: bytes.NewReader([]byte(old)), ContentType: aws.String("application/json")})
	require.NoError(t, err)

	run := func(args ...string) (string, error) {
		t.Helper()
		var out bytes.Buffer
		c := NewFleetCmd()
		c.SetArgs(append(args, "s3://"+e.bucket+"/nas", "--region", testRegion))
		c.SetOut(&out)
		c.SetErr(&out)
		c.SilenceUsage, c.SilenceErrors = true, true
		err := c.Execute()
		return out.String(), err
	}
	want := "heartbeat s3://" + e.bucket + "/" + key + ": " + floor.Message
	for _, args := range [][]string{{"status"}, {"monitor", "--once"}} {
		out, err := run(args...)
		require.Error(t, err, "fleet %v passed a heartbeat v0.57.0 wrote:\n%s", args, out)
		assert.Equal(t, ExitError, ExitCode(err), "fleet %v: %v", args, err)
		assert.Contains(t, err.Error(), want, "fleet %v", args)
		assert.NotContains(t, err.Error(), "kms:Decrypt", "fleet %v", args)
		if args[0] == "status" {
			assert.Contains(t, out, "host-new", "the writer this build wrote is still listed")
		}
	}
}
