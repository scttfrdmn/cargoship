package cmd

import (
	"io"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"
)

// readerCommands are the commands that read one upload from an S3_URL
// argument, each with the arguments it needs besides the URL.
func readerCommands(t *testing.T) []struct {
	name string
	cmd  func() *cobra.Command
	args func(url string) []string
} {
	t.Helper()
	out := t.TempDir()
	return []struct {
		name string
		cmd  func() *cobra.Command
		args func(url string) []string
	}{
		{"restore", NewRestoreCmd, func(u string) []string { return []string{u, out, "--all"} }},
		{"download", NewDownloadCmd, func(u string) []string { return []string{u, out} }},
		{"browse", NewBrowseCmd, func(u string) []string { return []string{u, out} }},
		{"shell", NewShellCmd, func(u string) []string { return []string{u} }},
		{"dvc stages", NewDVCCmd, func(u string) []string { return []string{"stages", u} }},
		{"dvc status", NewDVCCmd, func(u string) []string { return []string{"status", out, u} }},
		{"dvc export", NewDVCCmd, func(u string) []string { return []string{"export", u, out} }},
	}
}

// TestReaders_ResolveTargetLikeInfo pins #1238: restore, download, browse,
// shell and the dvc commands parsed S3_URL with their own copy of
// strings.Index(prefix, "/uploads/"). A URL without uploads/<id> was read as
// an upload ID (s3://b/prefix loaded s3://b//uploads/prefix and got a 404,
// exit 1), and the bucket-root form s3://b/uploads/<id> became the ID
// "uploads/<id>". Each must now refuse a malformed target before any AWS call
// with the usage error (exit 2) info gives through resolveUploadTarget.
func TestReaders_ResolveTargetLikeInfo(t *testing.T) {
	// Should a command get past the parse, it fails here, locally: nothing
	// in this test may reach a real AWS endpoint.
	t.Setenv("AWS_ENDPOINT_URL", "http://127.0.0.1:1")
	t.Setenv("AWS_ACCESS_KEY_ID", "test")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "test")
	t.Setenv("AWS_REGION", "us-east-1")
	t.Setenv("AWS_MAX_ATTEMPTS", "1")

	urls := []struct{ name, url string }{
		{"no uploads segment", "s3://b/prefix"},
		{"nested prefix, no uploads segment", "s3://b/p/q/u1"},
		{"bucket only", "s3://b"},
		{"empty upload id", "s3://b/p/uploads/"},
		{"not s3", "https://b/p/uploads/u1"},
	}
	for _, rc := range readerCommands(t) {
		for _, u := range urls {
			t.Run(rc.name+"/"+u.name, func(t *testing.T) {
				var b, p, id string
				want := resolveUploadTarget([]string{u.url}, &b, &p, &id)
				require.Error(t, want)

				c := rc.cmd()
				c.SetArgs(rc.args(u.url))
				c.SetOut(io.Discard)
				c.SetErr(io.Discard)
				c.SilenceUsage, c.SilenceErrors = true, true
				var got error
				_ = captureStdout(t, func() { got = c.Execute() })
				require.Error(t, got)
				require.Equal(t, ExitUsage, ExitCode(got), "%v", got)
				require.Equal(t, want.Error(), got.Error())
			})
		}
	}
}

// TestParseUploadURL covers every URL form the reader commands accept (#1238):
// a prefixed and a bucket-root upload, nested prefixes, and the slash forms
// #1118 normalizes.
func TestParseUploadURL(t *testing.T) {
	tests := []struct {
		url                      string
		bucket, prefix, uploadID string
	}{
		{"s3://b/uploads/u1", "b", "", "u1"},
		{"s3://b/uploads/u1/", "b", "", "u1"},
		{"s3://b//uploads/u1", "b", "", "u1"},
		{"s3://b/p/uploads/u1", "b", "p", "u1"},
		{"s3://b/p/q/uploads/u1", "b", "p/q", "u1"},
		{"s3://b/p/writers/w1/uploads/u1", "b", "p/writers/w1", "u1"},
		{"s3://b//p/uploads/u1/", "b", "p", "u1"},
	}
	for _, tt := range tests {
		t.Run(tt.url, func(t *testing.T) {
			b, p, id, err := parseUploadURL(tt.url)
			require.NoError(t, err)
			require.Equal(t, [3]string{tt.bucket, tt.prefix, tt.uploadID}, [3]string{b, p, id})
		})
	}
	for _, bad := range []string{"s3://b/prefix", "s3://b", "s3://b/p/uploads/", "b/uploads/u1"} {
		t.Run("refused "+bad, func(t *testing.T) {
			_, _, _, err := parseUploadURL(bad)
			require.Error(t, err)
			require.Equal(t, ExitUsage, ExitCode(err), "%v", err)
		})
	}
}
