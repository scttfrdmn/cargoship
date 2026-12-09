package cmd

import (
	"bytes"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// rootDetours are destination prefixes path.Join cleans to the bucket root.
var rootDetours = []string{".", "./", "x/..", "x/../", "./.", "x/y/../..", "x//..", "/./", "x/./.."}

// TestDestination_APrefixThatCleansToTheBucketRoot pins #2095 item 4. A
// destination prefix that path.Join cleans to the bucket root, s3://b/. or
// s3://b/x/.., names the root by a detour. A direct upload before #2052
// stored its files at the bucket root's keys, uploads/<id>/files/…, apart
// from its manifest under x/../uploads/<id>/, and nothing tells such a file
// from a bucket-root upload's, so it can't be read back. upload, sync, create
// upload and migrate took such a prefix. They refuse it now, exit 2, before
// any AWS call. sync --writer-id refused it already, as a fleet base with a
// "." or ".." segment (#1611).
func TestDestination_APrefixThatCleansToTheBucketRoot(t *testing.T) {
	t.Setenv("CARGOSHIP_BUDGET_STORE", filepath.Join(t.TempDir(), "budgets.json"))
	t.Setenv("AWS_REGION", "us-east-1")
	t.Setenv("AWS_ENDPOINT_URL", "http://127.0.0.1:1") // a command that got past the check can't reach AWS
	t.Setenv("CARGOSHIP_WRITER_ID", "")
	src := t.TempDir()
	for _, prefix := range rootDetours {
		for _, c := range []struct {
			name, what string
			args       []string
		}{
			{"upload", "DESTINATION", []string{"upload", src, "s3://b/" + prefix}},
			{"upload --resume", "DESTINATION", []string{"upload", src, "s3://b/" + prefix, "--resume"}},
			{"upload --writer-id", "DESTINATION", []string{"upload", src, "s3://b/" + prefix, "--writer-id", "w1"}},
			{"sync", "S3_URL", []string{"sync", src, "s3://b/" + prefix}},
			{"create upload", "--prefix", []string{"create", "upload", src, "--bucket", "b", "--prefix", prefix}},
			{"create upload --resume", "--prefix", []string{"create", "upload", src, "--bucket", "b", "--prefix", prefix,
				"--resume", "--upload-id", "20261208-u"}},
			{"migrate", "DESTINATION", []string{"migrate", "s3://b/archive.tar.zst", "s3://b/" + prefix}},
		} {
			t.Run(c.name+" "+prefix, func(t *testing.T) {
				var out bytes.Buffer
				root := NewRootCmd(&out)
				root.SetArgs(c.args)
				root.SetOut(&out)
				root.SetErr(&out)
				err := root.Execute()
				require.Error(t, err, out.String())
				assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
				assert.ErrorContains(t, err, c.what+` "`)
				assert.ErrorContains(t, err, "names the bucket root by a detour")
				assert.ErrorContains(t, err, "(#2095)")
			})
		}
	}
}

// TestRootDetourPrefix: only a prefix path.Join cleans to the bucket root is
// refused. The bucket root itself, and a prefix that cleans to another one,
// keeps an interior "//", or cleans above the root, are taken as before.
func TestRootDetourPrefix(t *testing.T) {
	for _, p := range rootDetours {
		assert.Error(t, rootDetourPrefix("--prefix", p, p, "no --prefix"), p)
	}
	for _, p := range []string{"", "/", "//", "x", "x/y", "x//y", "x/./y", "x/../y", "..", "../x", "x/../..", "...",
		".x", "x."} {
		assert.NoError(t, rootDetourPrefix("--prefix", p, p, "no --prefix"), p)
	}
}
