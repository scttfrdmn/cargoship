package cmd

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestVerifyCmd_HelpIsHonest: plain verify reads only the manifest, so its
// help must not claim it checks the data, and must point at --deep for that.
func TestVerifyCmd_HelpIsHonest(t *testing.T) {
	cmd := NewVerifyCmd()
	assert.Contains(t, cmd.Short, "--deep")
	assert.Contains(t, cmd.Long, "does NOT read the stored data", "should say plain verify does NOT read the stored data")
	assert.Contains(t, cmd.Long, "--deep checks the data")
	for _, claim := range []string{
		"by validating the manifest and checksums",
		"Detecting corrupted or incomplete uploads",
		"Validating data integrity before restore",
	} {
		assert.NotContains(t, cmd.Long, claim)
	}
	assert.Contains(t, cmd.Long, "2 - Usage error")
}

// TestVerifyCmd_UsageErrors: no bucket, no upload ID or a malformed S3 URL is
// the caller's mistake, so it exits ExitUsage (2), as the help and the guide
// say, not ExitError.
func TestVerifyCmd_UsageErrors(t *testing.T) {
	cases := []struct {
		name  string
		args  []string
		flags map[string]string
	}{
		{"no bucket", nil, map[string]string{"upload-id": "20261130-abcd1234"}},
		{"no upload ID", nil, map[string]string{"bucket": "b"}},
		{"invalid S3 URL", []string{"not-an-s3-url"}, nil},
		{"S3 URL without an upload", []string{"s3://b/prefix"}, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cmd := NewVerifyCmd()
			for k, v := range tc.flags {
				require.NoError(t, cmd.Flags().Set(k, v))
			}
			err := cmd.RunE(cmd, tc.args)
			require.Error(t, err)
			assert.True(t, errors.Is(err, ErrUsage), "%v", err)
		})
	}
}
