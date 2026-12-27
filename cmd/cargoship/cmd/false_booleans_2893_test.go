package cmd

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestFalseBooleans_2893AskForNothing pins #2893: v0.55.0's #2708 had an
// explicit =false of a boolean flag that applies only with another ask for
// nothing, and so not be refused, but cost report and config --generate
// still checked those flags with Changed, and refused =false, exit 2. Each
// case here gets past the flag check.
func TestFalseBooleans_2893AskForNothing(t *testing.T) {
	isolatedHome(t)
	for _, tt := range []struct {
		name    string
		args    []string
		refusal string
	}{
		{"cost report --text=false", []string{"cost", "report", "--text=false"}, "--text applies only to a compliance report"},
		{"config --generate --show=false", []string{"config", "--generate", "--show=false"}, "can't be combined with"},
		{"config --generate --validate=false", []string{"config", "--generate", "--validate=false"}, "can't be combined with"},
		{"config --generate --validate-detailed=false", []string{"config", "--generate", "--validate-detailed=false"},
			"can't be combined with"},
		{"config --generate --edit=false", []string{"config", "--generate", "--edit=false"}, "can't be combined with"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			out, err := runRootAll(t, tt.args...)
			if err != nil {
				assert.NotContains(t, err.Error(), tt.refusal, "refused:\n%s", out)
			}
			assert.NotContains(t, out, tt.refusal)
		})
	}

	// What does ask for something is refused still.
	for _, args := range [][]string{
		{"cost", "report", "--text"},
		{"config", "--generate", "--show"},
		{"config", "--generate", "--validate=true"},
		{"config", "--generate", "--file", "x.yaml"},
	} {
		_, err := runRootAll(t, args...)
		assert.Equal(t, ExitUsage, ExitCode(err), "%v: %v", args, err)
	}
}

// TestAlertsConfigure_AFlagAtItsDefaultAsksForNothing pins #2893's alerts
// part: a channel flag given to another channel is refused only when it
// asks for something, a value other than its default. --smtp-use-tls
// defaults to true, so --smtp-use-tls=true (or the bare flag) on cloudwatch
// asks for nothing and is taken; it was refused, exit 2. --smtp-use-tls=false
// asks for plain SMTP, which cloudwatch doesn't send, and is refused still.
func TestAlertsConfigure_AFlagAtItsDefaultAsksForNothing(t *testing.T) {
	for _, args := range [][]string{
		{"cloudwatch", "--smtp-use-tls=true"},
		{"cloudwatch", "--smtp-use-tls"},
		{"slack", "--webhook-url", "https://hooks.example.com/x", "--smtp-port", "587"},
		{"webhook", "--webhook-url", "https://x.example/hook", "--username", "CargoShip Monitor"},
	} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			alertsStore(t)
			out, err := runAlerts(t, append([]string{"configure"}, args...)...)
			require.NoError(t, err, out)
		})
	}
	alertsStore(t)
	_, err := runAlerts(t, "configure", "cloudwatch", "--smtp-use-tls=false")
	require.ErrorIs(t, err, ErrUsage)
	assert.Contains(t, err.Error(), "--smtp-use-tls applies only to alerts configure email")
}
