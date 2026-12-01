package cmd

import (
	"io"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestFleetCommandsRefuseWildcardWriterIDs pins #1028 at the commands. With
// --writer-id "." the policy granted PutObject on writers/* (every writer), and
// scuttle --purge-data aimed at every writer's config; "*" and "?" were IAM
// wildcards in the policy resource. Each is refused before anything is emitted
// or any AWS call is made.
func TestFleetCommandsRefuseWildcardWriterIDs(t *testing.T) {
	for _, id := range []string{".", "*", "w?", "${aws:username}"} {
		t.Run(id, func(t *testing.T) {
			out, err := runGhostship(t, "iam-policy", "s3://b/base", "--writer-id", id)
			require.Error(t, err, "iam-policy emitted a policy for writer id %q:\n%s", id, out)
			assert.NotContains(t, out, "arn:aws:s3:::", "no policy may be emitted")

			_, err = runGhostship(t, "scuttle", id, "--purge-data", "s3://b/base", "--yes")
			require.Error(t, err, "scuttle accepted writer id %q", id)
			assert.Contains(t, err.Error(), "writer id")

			_, err = runGhostship(t, "init", "s3://b/base", "--writer-id", id, "--public-key", "unused.pem", "--out", t.TempDir())
			require.Error(t, err)
			assert.Contains(t, err.Error(), "writer-id")

			c := NewSyncCmd()
			c.SetOut(io.Discard)
			c.SetErr(io.Discard)
			c.SetArgs([]string{t.TempDir(), "s3://b/base", "--writer-id", id})
			err = c.Execute()
			require.Error(t, err)
			assert.Contains(t, err.Error(), "writer-id")
		})
	}
}
