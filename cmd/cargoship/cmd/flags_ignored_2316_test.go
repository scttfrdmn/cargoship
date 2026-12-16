package cmd

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestAlertsConfigure_RefusesAnotherChannelsFlags pins #2316: `alerts
// configure <channel>` took every channel's flags, and dropped the other
// channels' without a word. `alerts configure cloudwatch --smtp-host …
// --recipients … --webhook-url …` exited 0 and even printed that
// --webhook-url isn't persisted. Each is a usage error now, before anything is
// saved.
func TestAlertsConfigure_RefusesAnotherChannelsFlags(t *testing.T) {
	email := []string{"--smtp-host", "smtp.example.com", "--smtp-from", "cargoship@example.com", "--recipients", "a@example.com"}
	for _, tc := range []struct {
		name string
		args []string
		says string // the flags named, and the channels they apply to
	}{
		{"cloudwatch with email and webhook flags",
			[]string{"cloudwatch", "--smtp-host", "smtp.example.com", "--recipients", "a@example.com",
				"--webhook-url", "https://x.example/hook"},
			"--smtp-host, --recipients apply only to alerts configure email"},
		{"cloudwatch with --webhook-url", []string{"cloudwatch", "--webhook-url", "https://x.example/hook"},
			"--webhook-url applies only to alerts configure slack or webhook"},
		{"email with --namespace", append([]string{"email", "--namespace", "X/Y"}, email...),
			"--namespace applies only to alerts configure cloudwatch"},
		{"email with --channel", append([]string{"email", "--channel", "#ops"}, email...),
			"--channel applies only to alerts configure slack"},
		{"webhook with --channel and --username",
			[]string{"webhook", "--webhook-url", "https://x.example/hook", "--channel", "#ops", "--username", "bot"},
			"--channel, --username apply only to alerts configure slack"},
		{"slack with --smtp-use-tls=false", []string{"slack", "--webhook-url", "https://hooks.example.com/x", "--smtp-use-tls=false"},
			"--smtp-use-tls applies only to alerts configure email"},
		{"webhook with --smtp-port", []string{"webhook", "--webhook-url", "https://x.example/hook", "--smtp-port", "25"},
			"--smtp-port applies only to alerts configure email"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			alertsStore(t)
			out, err := runAlerts(t, append([]string{"configure"}, tc.args...)...)
			require.ErrorIs(t, err, ErrUsage, "exit 2\n%s", out)
			assert.Contains(t, err.Error(), tc.says)
			assert.NotContains(t, out, "configured", "nothing is saved")

			cfg, err := runAlerts(t, "config", "--json")
			require.NoError(t, err, cfg)
			var saved map[string]any
			require.NoError(t, json.Unmarshal([]byte(cfg[strings.Index(cfg, "{"):]), &saved), cfg)
			for _, enabled := range []string{"email_enabled", "slack_enabled", "webhook_enabled", "cloudwatch_enabled"} {
				assert.Equal(t, false, saved[enabled], "%s: the refused run saved nothing", enabled)
			}
		})
	}

	t.Run("a channel's own flags are taken", func(t *testing.T) {
		alertsStore(t)
		out, err := runAlerts(t, "configure", "slack", "--webhook-url", "https://hooks.example.com/x",
			"--channel", "#ops", "--username", "bot")
		require.NoError(t, err, out)
		out, err = runAlerts(t, append([]string{"configure", "email", "--smtp-port", "25", "--smtp-use-tls=false"}, email...)...)
		require.NoError(t, err, out)
		out, err = runAlerts(t, "configure", "cloudwatch", "--namespace", "X/Y")
		require.NoError(t, err, out)
	})
}

// TestRoot_RefusesObservabilityFlagsThatDoNothing pins #2316's root flags:
// --pprof-addr is read only with --pprof, and --allow-public-observability
// only with --pprof or upload's --prometheus-addr, so each was accepted and
// dropped without a word. Each is a usage error now, before the command runs.
func TestRoot_RefusesObservabilityFlagsThatDoNothing(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		says string
	}{
		{"--pprof-addr without --pprof", []string{"config", "--pprof-addr", "localhost:7060"},
			"--pprof-addr applies only with --pprof"},
		{"--allow-public-observability without --pprof", []string{"config", "--allow-public-observability"},
			"--allow-public-observability applies only with --pprof"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			alertsStore(t)
			out, err := runAlerts(t, tc.args...)
			require.ErrorIs(t, err, ErrUsage, "exit 2\n%s", out)
			assert.Contains(t, err.Error(), tc.says)
		})
	}

	t.Run("--allow-public-observability=false asks for nothing", func(t *testing.T) {
		alertsStore(t)
		out, err := runAlerts(t, "config", "--allow-public-observability=false")
		require.NoError(t, err, out)
	})

	// --transporter bogus stops an upload at a usage check of its own, before
	// any AWS call, so a run the root's check lets through reaches no AWS.
	t.Run("upload names --prometheus-addr too", func(t *testing.T) {
		out, err := runRootAll(t, "upload", t.TempDir(), "s3://cargoship-test-2316/p", "--allow-public-observability",
			"--transporter", "bogus")
		require.ErrorIs(t, err, ErrUsage, "exit 2\n%s", out)
		assert.Contains(t, err.Error(), "--allow-public-observability applies only with --pprof or --prometheus-addr")
	})

	t.Run("upload with --prometheus-addr takes it", func(t *testing.T) {
		out, err := runRootAll(t, "upload", t.TempDir(), "s3://cargoship-test-2316/p", "--allow-public-observability",
			"--prometheus-addr", "0.0.0.0:9", "--transporter", "bogus")
		require.ErrorIs(t, err, ErrUsage, out)
		assert.Contains(t, err.Error(), `invalid --transporter "bogus"`)
	})
}
