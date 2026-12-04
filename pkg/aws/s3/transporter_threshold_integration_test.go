//go:build integration

package s3

import (
	"bytes"
	"context"
	"fmt"
	"testing"
	"time"

	awsconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// TestTransporter_MultipartThreshold pins #1493 against the emulator:
// S3Config.MultipartThreshold was validated and never read, so the Transporter
// switched to multipart at transfermanager's 16 MiB default whatever it said.
// An archive at or over the threshold is now a multipart upload (it has an
// upload ID), and one under it a single PUT.
func TestTransporter_MultipartThreshold(t *testing.T) {
	client := createSubstrateS3Client(t)
	bucket := fmt.Sprintf("threshold-1493-%d", time.Now().UnixNano())
	createSubstrateTestBucket(t, client, bucket)
	const mib = 1 << 20
	for _, tc := range []struct {
		name      string
		threshold int64
		size      int
		wantMPU   bool
	}{
		{"10 MiB archive, 8 MiB threshold", 8 * mib, 10 * mib, true},
		{"20 MiB archive, 64 MiB threshold", 64 * mib, 20 * mib, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tr := NewTransporter(client, awsconfig.S3Config{
				Bucket: bucket, StorageClass: awsconfig.StorageClassStandard,
				MultipartThreshold: tc.threshold, MultipartChunkSize: 5 * mib, Concurrency: 2,
			})
			res, err := tr.Upload(context.Background(), Archive{
				Key: fmt.Sprintf("k-%d", tc.size), Reader: bytes.NewReader(make([]byte, tc.size)), Size: int64(tc.size),
			})
			if err != nil {
				t.Fatal(err)
			}
			if got := res.UploadID != ""; got != tc.wantMPU {
				t.Fatalf("multipart = %v (upload ID %q), want %v", got, res.UploadID, tc.wantMPU)
			}
		})
	}
}
