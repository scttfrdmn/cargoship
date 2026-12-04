//go:build integration

package cmd

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// runWithStdin is runOut with stdin reading input.
func runWithStdin(t *testing.T, input string, c *cobra.Command, args ...string) (string, error) {
	t.Helper()
	r, w, err := os.Pipe()
	require.NoError(t, err)
	_, err = w.WriteString(input)
	require.NoError(t, err)
	require.NoError(t, w.Close())
	orig := os.Stdin
	os.Stdin = r
	defer func() { os.Stdin = orig; _ = r.Close() }()
	return runOut(t, c, args...)
}

// copyUploadToPrefix copies every object of upload id from prefix to
// newPrefix, as an operator moving an archive would, and returns the copy's
// URL. The copied manifest still records prefix.
func (e *uploadEmulator) copyUploadToPrefix(t *testing.T, prefix, id, newPrefix string) string {
	t.Helper()
	for _, k := range e.keys(t, prefix+"/uploads/"+id) {
		_, err := e.s3.CopyObject(context.Background(), &s3.CopyObjectInput{
			Bucket:     aws.String(e.bucket),
			CopySource: aws.String(e.bucket + "/" + k),
			Key:        aws.String(newPrefix + strings.TrimPrefix(k, prefix)),
		})
		require.NoError(t, err)
	}
	return "s3://" + e.bucket + "/" + newPrefix + "/uploads/" + id
}

// TestDeclinedOrRefusedDeletesExitOne pins #1464: a declined delete or
// scuttle prompt exited 0, as did a `delete --dry-run` that reported the
// delete "would be REFUSED", while a declined `upload --auto-tier` exited 1.
// Each now exits 1, so a script can tell "deleted" from "not deleted". The
// command has printed why, so no error line is added.
func TestDeclinedOrRefusedDeletesExitOne(t *testing.T) {
	e := newUploadEmulator(t)
	_, err := e.upload(t, smallTree(t), "p")
	require.NoError(t, err)
	id := uploadIDFromKeys(t, "p", e.keys(t, "p"))
	url := "s3://" + e.bucket + "/p/uploads/" + id
	keys := e.keys(t, "p")

	notDeleted := func(t *testing.T, out string, err error, want string) {
		t.Helper()
		require.Error(t, err, "nothing was deleted, yet it exited 0:\n%s", out)
		assert.Equal(t, ExitError, ExitCode(err), "%v", err)
		assert.True(t, IsSilent(err), "the command already said why: %v", err)
		assert.Contains(t, out, want)
		assert.ElementsMatch(t, keys, e.keys(t, "p"), "nothing may be deleted")
	}

	t.Run("delete declined", func(t *testing.T) {
		out, err := runWithStdin(t, "no\n", NewDeleteCmd(), url, "--region", testRegion)
		notDeleted(t, out, err, "Deletion cancelled")
	})
	t.Run("delete --dry-run that would be refused", func(t *testing.T) {
		moved := e.copyUploadToPrefix(t, "p", id, "q")
		out, err := runOut(t, NewDeleteCmd(), moved, "--dry-run", "--region", testRegion)
		notDeleted(t, out, err, "would be REFUSED")
	})
	t.Run("scuttle declined", func(t *testing.T) {
		out, err := runWithStdin(t, "not-the-bucket\n", NewScuttleCmd(), "--bucket", e.bucket, "--prefix", "p", "--region", testRegion)
		notDeleted(t, out, err, "Scuttle cancelled")
	})
	t.Run("dataset prune declined", func(t *testing.T) {
		v1, _ := twoVersionSync(t, e, smallTree(t), "d")
		before := e.keys(t, "d")
		out, err := runWithStdin(t, "no\n", NewDatasetCmd(), "prune", "s3://"+e.bucket+"/d", "--dataset-id", v1,
			"--keep-last", "1", "--region", testRegion)
		require.Error(t, err, "nothing was pruned, yet it exited 0:\n%s", out)
		assert.Equal(t, ExitError, ExitCode(err), "%v", err)
		assert.True(t, IsSilent(err), "the command already said why: %v", err)
		assert.Contains(t, out, "Prune cancelled")
		assert.ElementsMatch(t, before, e.keys(t, "d"), "nothing may be deleted")
	})
}
