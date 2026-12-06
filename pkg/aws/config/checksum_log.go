package config

import "github.com/aws/aws-sdk-go-v2/service/s3"

// WithoutChecksumSkipLogs is an S3 client option that stops the SDK logging
// each GetObject response it doesn't validate a checksum for (#1631). The SDK
// logs "Response has no supported checksum. Not validating response payload."
// at debug level for a response with no checksum, which every ranged GET is,
// and "Skipped validation of multipart checksum." for a multipart object. It
// logs them through the config's logger, which LoadDefaultConfig points at
// stderr, so they printed without --verbose and landed in agent logs. The
// option changes only the logging: the SDK still validates every checksum a
// response does carry.
func WithoutChecksumSkipLogs(o *s3.Options) {
	o.DisableLogOutputChecksumValidationSkipped = true
}
