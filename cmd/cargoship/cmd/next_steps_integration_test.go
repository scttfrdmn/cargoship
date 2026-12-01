//go:build integration

package cmd

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/require"
)

// TestUploadNextSteps_RunAgainstTheUpload pins #994 end to end: each command
// upload prints as a next step, and the delete form the docs give, runs as
// printed against the upload it names, at a prefix and at the bucket root.
func TestUploadNextSteps_RunAgainstTheUpload(t *testing.T) {
	for _, prefix := range []string{"next-steps/a", ""} {
		t.Run("prefix="+prefix, func(t *testing.T) {
			e := newUploadEmulator(t)
			src := writeSourceTree(t, map[string]string{
				"a.txt":     "cargoship-test next steps a\n",
				"sub/b.txt": "cargoship-test next steps b\n",
			})
			out, err := e.upload(t, src, prefix)
			require.NoError(t, err, out)

			listPrefix := "uploads/"
			if prefix != "" {
				listPrefix = prefix + "/uploads/"
			}
			listed, err := e.s3.ListObjectsV2(context.Background(), &s3.ListObjectsV2Input{
				Bucket: aws.String(e.bucket), Prefix: aws.String(listPrefix)})
			require.NoError(t, err)
			var keys []string
			for _, o := range listed.Contents {
				// uploadIDFromKeys looks under prefix+"/uploads/".
				keys = append(keys, strings.TrimSuffix(prefix+"/uploads/", listPrefix)+aws.ToString(o.Key))
			}
			id := uploadIDFromKeys(t, prefix, keys)

			var lines []string
			for _, s := range uploadNextSteps(e.bucket, prefix, id) {
				lines = append(lines, s.command)
			}
			lines = append(lines, "cargoship delete "+uploadURL(e.bucket, prefix, id)+" --dry-run")
			for _, line := range lines {
				var buf bytes.Buffer
				root := NewRootCmd(&buf)
				root.SetArgs(strings.Fields(line)[1:])
				root.SetErr(&buf)
				err := root.Execute()
				require.NoError(t, err, "%s failed as printed (exit %d): %s", line, ExitCode(err), buf.String())
			}
		})
	}
}
