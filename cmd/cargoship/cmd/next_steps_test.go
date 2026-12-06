package cmd

import (
	"io"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// nextStepLines returns every command line upload prints as a next step, plus
// the delete form the docs give, for a few prefix shapes.
func nextStepLines() []string {
	var lines []string
	for _, prefix := range []string{"archives", "", "team/proj"} {
		for _, s := range uploadNextSteps("my-bucket", prefix, "20260721-a1b2c3") {
			lines = append(lines, s.command)
		}
		lines = append(lines, "cargoship delete "+uploadURL("my-bucket", prefix, "20260721-a1b2c3")+" --dry-run")
	}
	return lines
}

// TestUploadNextSteps_ParseThroughCobra pins #994: upload's success message
// told the user to run `cargoship list s3://…/uploads/<id>`, and list (like
// delete) took only --bucket/--upload-id, so the printed command exited 2. Every
// printed line must get through cobra's argument and required-flag checks.
func TestUploadNextSteps_ParseThroughCobra(t *testing.T) {
	for _, line := range nextStepLines() {
		t.Run(line, func(t *testing.T) {
			args := strings.Fields(line)
			require.Equal(t, "cargoship", args[0])
			root := NewRootCmd(io.Discard)
			c, rest, err := root.Find(args[1:])
			require.NoError(t, err)
			require.NoError(t, c.ParseFlags(rest))
			require.NoError(t, c.ValidateArgs(c.Flags().Args()), "%s: refused as printed", line)
			require.NoError(t, c.ValidateRequiredFlags(), "%s: refused as printed", line)
			require.NoError(t, c.ValidateFlagGroups(), "%s: refused as printed", line)
		})
	}
}

// TestResolveUploadTarget covers the parser info, list and delete share: the URL
// fills what the flags left empty, a set flag wins, and a missing or malformed
// target is a usage error (exit 2).
func TestResolveUploadTarget(t *testing.T) {
	tests := []struct {
		name                     string
		args                     []string
		bucket, prefix, uploadID string
		want                     [3]string
		wantUsage                bool
	}{
		{name: "url with prefix", args: []string{"s3://b/p/q/uploads/u1"}, want: [3]string{"b", "p/q", "u1"}},
		{name: "url at root", args: []string{"s3://b/uploads/u1"}, want: [3]string{"b", "", "u1"}},
		{name: "url with trailing slash", args: []string{"s3://b/p/uploads/u1/"}, want: [3]string{"b", "p", "u1"}},
		{name: "flags only", bucket: "b", prefix: "p", uploadID: "u1", want: [3]string{"b", "p", "u1"}},
		// #1340: a flag that disagrees with the URL used to win silently.
		{name: "a flag that disagrees is a usage error", args: []string{"s3://b/p/uploads/u1"}, uploadID: "u2", wantUsage: true},
		{name: "a flag that agrees", args: []string{"s3://b/p/uploads/u1"}, uploadID: "u1", want: [3]string{"b", "p", "u1"}},
		{name: "nothing", wantUsage: true},
		{name: "no upload id", bucket: "b", wantUsage: true},
		{name: "not s3", args: []string{"https://b/p/uploads/u1"}, wantUsage: true},
		{name: "no uploads segment", args: []string{"s3://b/p/u1"}, wantUsage: true},
		// #1620: the URL's ID was checked for "/" and the "uploads" marker,
		// and a flag-given ID wasn't.
		{name: "--upload-id with a slash", bucket: "b", uploadID: "a/b", wantUsage: true},
		{name: "--upload-id uploads", bucket: "b", uploadID: "uploads", wantUsage: true},
		{name: "--upload-id naming a nested key", bucket: "b", prefix: "p", uploadID: "u1/manifest.json.gz", wantUsage: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b, p, u := tt.bucket, tt.prefix, tt.uploadID
			err := resolveUploadTarget(tt.args, &b, &p, &u)
			if tt.wantUsage {
				require.Error(t, err)
				require.Equal(t, ExitUsage, ExitCode(err), "%v", err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.want, [3]string{b, p, u})
		})
	}
}

// TestUploadIDFlag_RefusedWithASlash pins #1620 in each command that takes
// --upload-id: an ID with "/" in it, or the "uploads" marker, is a usage error
// before any S3 request.
func TestUploadIDFlag_RefusedWithASlash(t *testing.T) {
	for _, path := range [][]string{{"info"}, {"list"}, {"delete"}, {"verify"}, {"cost", "upload"}} {
		for _, id := range []string{"a/b", "uploads"} {
			t.Run(strings.Join(path, " ")+" "+id, func(t *testing.T) {
				fake := configHome(t, "")
				out, err := runRootAll(t, append(path, "--bucket", "b", "--upload-id", id)...)
				require.Error(t, err, out)
				require.Equal(t, ExitUsage, ExitCode(err), "%v", err)
				require.Contains(t, err.Error(), "is not an upload ID")
				require.Empty(t, fake.seen(), "an S3 request was sent")
			})
		}
	}
}

// TestUploadURL_RootPrefixHasNoEmptySegment pins the URL upload prints for an
// upload at the bucket root: "s3://b//uploads/<id>" before #994.
func TestUploadURL_RootPrefixHasNoEmptySegment(t *testing.T) {
	require.Equal(t, "s3://b/uploads/u1", uploadURL("b", "", "u1"))
	require.Equal(t, "s3://b/p/q/uploads/u1", uploadURL("b", "p/q/", "u1"))
}
