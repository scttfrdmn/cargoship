package cmd

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/manifest"
)

// TestS3URLParsers_NormalizePrefix pins #1118. After #1094 the upload parser
// trimmed a prefix's slashes, but the other URL parsers passed "s3://b//p" and
// "s3://b//" through as "/p" and "/", which then built leading-slash keys:
// "/p/…" and "//…" are different S3 objects from "p/…". Every parser that
// yields an archive prefix returns the one normalized form.
func TestS3URLParsers_NormalizePrefix(t *testing.T) {
	parsers := map[string]func(string) (string, string, error){
		"parseS3Destination":  parseS3Destination,
		"parseS3URL":          parseS3URL,
		"manifest.ParseS3URL": manifest.ParseS3URL,
		"parseBalanceS3URL":   parseBalanceS3URL,
	}
	for _, tc := range []struct{ url, prefix string }{
		{"s3://b", ""},
		{"s3://b/", ""},
		{"s3://b//", ""},
		{"s3://b///", ""},
		{"s3://b/p", "p"},
		{"s3://b/p/", "p"},
		{"s3://b//p", "p"},
		{"s3://b//p//", "p"},
		{"s3://b/p/q", "p/q"},
		{"s3://b//p/q/", "p/q"},
		{"s3://b//p/uploads/u1", "p/uploads/u1"},
	} {
		for name, parse := range parsers {
			t.Run(name+" "+tc.url, func(t *testing.T) {
				bucket, prefix, err := parse(tc.url)
				require.NoError(t, err)
				assert.Equal(t, "b", bucket)
				assert.Equal(t, tc.prefix, prefix)
			})
		}
	}
}
