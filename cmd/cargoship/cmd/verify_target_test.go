package cmd

import (
	"io"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestVerify_ResolvesTargetLikeInfo pins #1210: verify parsed its
// s3://bucket/prefix/uploads/<id> argument with its own copy of the code
// info, list and delete share (resolveUploadTarget, #1185), so the four could
// disagree. Every target that is a usage error must give verify the same
// error resolveUploadTarget gives, before any AWS call.
func TestVerify_ResolvesTargetLikeInfo(t *testing.T) {
	tests := []struct {
		name  string
		args  []string
		flags []string
	}{
		{name: "nothing"},
		{name: "no upload id", flags: []string{"--bucket", "b"}},
		{name: "no bucket", flags: []string{"--upload-id", "u1"}},
		{name: "not s3", args: []string{"https://b/p/uploads/u1"}},
		{name: "no uploads segment", args: []string{"s3://b/p/u1"}},
		{name: "empty upload id", args: []string{"s3://b/p/uploads/"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var b, p, u string
			for i := 0; i+1 < len(tt.flags); i += 2 {
				switch tt.flags[i] {
				case "--bucket":
					b = tt.flags[i+1]
				case "--upload-id":
					u = tt.flags[i+1]
				}
			}
			want := resolveUploadTarget(tt.args, &b, &p, &u)
			require.Error(t, want)

			c := NewVerifyCmd()
			c.SetArgs(append(append([]string{}, tt.args...), tt.flags...))
			c.SetOut(io.Discard)
			c.SetErr(io.Discard)
			c.SilenceUsage, c.SilenceErrors = true, true
			got := c.Execute()
			require.Error(t, got)
			require.Equal(t, ExitUsage, ExitCode(got), "%v", got)
			require.Equal(t, want.Error(), got.Error())
		})
	}
}
