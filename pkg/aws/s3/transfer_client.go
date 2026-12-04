package s3

import (
	"slices"
	"time"

	"github.com/aws/aws-sdk-go-v2/feature/s3/transfermanager"
)

// AbortTimeout bounds the AbortMultipartUpload a failed multipart upload sends,
// which runs on a context of its own (#1437).
const AbortTimeout = 30 * time.Second

// NewTransferClient returns a transfermanager client for client with optFns
// applied, which aborts a failed multipart upload on a fresh context (#1437).
//
// transfermanager aborts a failed multipart upload on the caller's context
// unless Options.FailTimeout is set. An interrupted upload's context is the one
// the interrupt cancelled, so the abort never reached S3, and the multipart
// upload stayed open: its parts billed, and invisible to an object listing.
// Every transfermanager client in CargoShip is built here. An optFns that sets
// its own FailTimeout keeps it.
func NewTransferClient(client transfermanager.S3APIClient, optFns ...func(*transfermanager.Options)) *transfermanager.Client {
	return transfermanager.New(client, append(slices.Clip(optFns), func(o *transfermanager.Options) {
		if o.FailTimeout <= 0 {
			o.FailTimeout = AbortTimeout
		}
	})...)
}
