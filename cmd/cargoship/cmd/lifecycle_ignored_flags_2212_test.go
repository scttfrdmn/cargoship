package cmd

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestRefuseLifecycleIgnoredFlags pins #2212 without the emulator: each flag
// the chosen operation doesn't use is a usage error, refused before the
// bucket is reached. The integration test shows what --remove --prefix did.
func TestRefuseLifecycleIgnoredFlags(t *testing.T) {
	prev := newLifecycleAWS
	t.Cleanup(func() { newLifecycleAWS = prev })
	newLifecycleAWS = func(context.Context, string, string) (lifecycleAWS, error) {
		return lifecycleAWS{}, errors.New("reached AWS")
	}
	for _, tt := range []struct {
		name string
		args []string
		want string // "" for no usage error
	}{
		{"--remove --prefix", []string{"--bucket", "b", "--remove", "--prefix", "x"}, "--remove removes every CargoShip rule in the bucket, whatever its prefix"},
		{"--export --prefix", []string{"--bucket", "b", "--export", "f.json", "--prefix", "x"}, "--export writes every rule"},
		{"--import --prefix", []string{"--bucket", "b", "--import", "f.json", "--prefix", "x"}, "--import applies the file's rules"},
		{"show --prefix", []string{"--bucket", "b", "--prefix", "x"}, "showing the rules shows every rule"},
		{"--list-templates --bucket", []string{"--list-templates", "--bucket", "b"}, "--list-templates reads no bucket, so it takes no --bucket"},
		{"--list-templates --prefix --region", []string{"--list-templates", "--prefix", "p", "--region", "us-west-2"}, "takes no --prefix or --region"},
		{"--template --prefix still applies", []string{"--bucket", "b", "--template", "archive-optimization", "--prefix", "x"}, ""},
		{"--remove alone still removes", []string{"--bucket", "b", "--remove"}, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var out bytes.Buffer
			c := NewLifecycleCmd()
			c.SetArgs(tt.args)
			c.SetOut(&out)
			c.SetErr(&out)
			c.SilenceUsage, c.SilenceErrors = true, true
			err := c.Execute()
			require.Error(t, err, "it reaches AWS or refuses")
			if tt.want == "" {
				assert.Contains(t, err.Error(), "reached AWS", "a flag the operation uses is refused")
				return
			}
			assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
			assert.Contains(t, err.Error(), tt.want)
		})
	}
}
