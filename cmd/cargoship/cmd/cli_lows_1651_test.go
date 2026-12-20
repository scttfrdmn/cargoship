package cmd

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
	"github.com/scttfrdmn/cargoship/pkg/aws/cost"
)

// TestGhostshipFleetCommands_UsageErrors pins #1651 item 1: ghostship init and
// iam-policy exited 1 for a --writer-id that is missing or invalid, a usage
// error, and took any --kms-key-arn, "not-an-arn" included, into the policy.
// Each is now a usage error (exit 2), and init writes no bundle.
func TestGhostshipFleetCommands_UsageErrors(t *testing.T) {
	t.Setenv("AWS_REGION", "us-east-1")
	t.Setenv("AWS_ENDPOINT_URL", "http://127.0.0.1:1") // nothing here may reach AWS
	t.Setenv("CARGOSHIP_WRITER_ID", "")
	keyDir := t.TempDir()
	if out, err := runGhostship(t, "config-keygen", "--out", keyDir); err != nil {
		t.Fatalf("config-keygen: %v\n%s", err, out)
	}
	pub := filepath.Join(keyDir, "config-signing-public.pem")
	const alias = "arn:aws:kms:us-west-2:111122223333:alias/my-key"

	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"init without --writer-id", []string{"init", "s3://b/nas", "--public-key", pub}, "--writer-id is required"},
		{"init --writer-id a/b", []string{"init", "s3://b/nas", "--writer-id", "a/b", "--public-key", pub}, "invalid --writer-id"},
		{"init --kms-key-arn not-an-arn", []string{"init", "s3://b/nas", "--writer-id", "w1", "--public-key", pub,
			"--kms-key-arn", "not-an-arn"}, "not a KMS key ARN"},
		{"init --kms-key-arn alias ARN", []string{"init", "s3://b/nas", "--writer-id", "w1", "--public-key", pub,
			"--kms-key-arn", alias}, "an alias ARN"},
		{"iam-policy --writer-id a/b", []string{"iam-policy", "s3://b/nas", "--writer-id", "a/b"}, "invalid --writer-id"},
		{"iam-policy --kms-key-arn not-an-arn", []string{"iam-policy", "s3://b/nas", "--writer-id", "w1",
			"--kms-key-arn", "not-an-arn"}, "not a KMS key ARN"},
		{"iam-policy --kms-key-arn alias ARN", []string{"iam-policy", "s3://b/nas", "--kms-key-arn", alias}, "an alias ARN"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bundle := filepath.Join(t.TempDir(), "bundle")
			args := tc.args
			if args[0] == "init" {
				args = append(append([]string(nil), args...), "--out", bundle)
			}
			out, err := runGhostship(t, args...)
			require.Error(t, err, "accepted:\n%s", out)
			assert.Equal(t, ExitUsage, ExitCode(err), "exit code for %v", err)
			assert.Contains(t, err.Error(), tc.want)
			_, statErr := os.Stat(bundle)
			assert.True(t, os.IsNotExist(statErr), "init wrote a bundle for a refused command")
		})
	}
}

// TestConfigCommand_StorageClassAsTheWritersRead pins #1651 item 2: config
// --validate and --show refused storage.default_storage_class "standard",
// which every writer upper-cases and takes. Their check is now the writers'
// (validateStorageClassFlag), REDUCED_REDUNDANCY still refused.
func TestConfigCommand_StorageClassAsTheWritersRead(t *testing.T) {
	configHome(t, "storage:\n  default_storage_class: standard\n")
	out, err := runRootAll(t, "config", "--validate")
	require.NoError(t, err, out)
	assert.Contains(t, out, "✅ Storage Class: standard (STANDARD)", "the class the writers use is shown")
	out, err = runRootAll(t, "config", "--show")
	require.NoError(t, err, out)

	configHome(t, "storage:\n  default_storage_class: REDUCED_REDUNDANCY\n")
	out, err = runRootAll(t, "config", "--validate")
	require.Error(t, err, "REDUCED_REDUNDANCY is refused by every writer:\n%s", out)
	assert.Equal(t, ExitUsage, ExitCode(err), "as the writers refuse it (#2616): %v", err)
	assert.Contains(t, out, `storage.default_storage_class "REDUCED_REDUNDANCY" is not a storage class`)
}

// TestConfigGenerate_RefusesTheOtherModes pins #1651 item 8: config
// --generate prints the example and returned, so --file, --validate, --show,
// --edit and --format given with it were dropped without a word.
func TestConfigGenerate_RefusesTheOtherModes(t *testing.T) {
	configHome(t, "aws:\n  region: eu-west-2\n")
	for _, extra := range [][]string{
		{"--file", "x.yaml"}, {"--validate"}, {"--validate-detailed"}, {"--show"}, {"--edit"}, {"--format", "json"},
	} {
		t.Run(extra[0], func(t *testing.T) {
			out, err := runRootAll(t, append([]string{"config", "--generate"}, extra...)...)
			require.Error(t, err, "config --generate %v ran:\n%s", extra, out)
			assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
			assert.Contains(t, err.Error(), extra[0])
			assert.NotContains(t, out, "CargoShip configuration.", "nothing is printed")
		})
	}
	out, err := runRootAll(t, "config", "--generate")
	require.NoError(t, err, out)
	assert.Contains(t, out, "CargoShip configuration.")
}

// TestCostReport_TextWithJSON pins #1651 item 8: a compliance report with
// --text and --json was JSON, and --text was dropped.
func TestCostReport_TextWithJSON(t *testing.T) {
	configHome(t, "aws:\n  region: eu-west-2\n")
	for _, args := range [][]string{
		{"cost", "report", "--budget", "p1", "--grant", "NSF-1", "--text", "--json"},
		{"cost", "report", "--format", "compliance", "--budget", "p1", "--grant", "NSF-1", "--text", "--json"},
	} {
		out, err := runRootAll(t, args...)
		require.Error(t, err, "%v ran:\n%s", args, out)
		assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
		assert.Contains(t, err.Error(), "--text")
		assert.Contains(t, err.Error(), "--json")
	}
}

// TestAlertsConfig_SaysWhetherAWebhookURLIsSet pins #1651 item 6: alerts
// config printed "Webhook: (configured)" for an enabled Slack channel
// whatever the environment held, though the URL is never stored: with no
// CARGOSHIP_SLACK_WEBHOOK_URL every Slack alert is skipped. The webhook
// channel said nothing either way.
func TestAlertsConfig_SaysWhetherAWebhookURLIsSet(t *testing.T) {
	t.Setenv("CARGOSHIP_BUDGET_STORE", filepath.Join(t.TempDir(), "budgets.json"))
	t.Setenv("CARGOSHIP_SLACK_WEBHOOK_URL", "https://hooks.slack.com/services/T0/B0/SLACKSECRET")
	t.Setenv("CARGOSHIP_WEBHOOK_URL", "https://alerts.example.com/hooks/HOOKSECRET")

	dc := cargoconfig.DefaultAWSConfig()
	dc.CostControl.Pricing.UseAWSPricingAPI = false
	mgr, err := cost.NewManager(&dc.CostControl, aws.Config{}, nil)
	require.NoError(t, err)
	cfg := cost.DefaultBudgetAlertConfig()
	cfg.SlackEnabled, cfg.WebhookEnabled, cfg.WebhookTimeout = true, true, time.Second
	require.NoError(t, mgr.UpdateAlertConfig(cfg))

	show := func() string {
		t.Helper()
		var runErr error
		out := captureStdout(t, func() { runErr = runAlertsConfig(context.Background(), false) })
		require.NoError(t, runErr, out)
		for _, secret := range []string{"SLACKSECRET", "HOOKSECRET"} {
			assert.NotContains(t, out, secret)
		}
		return out
	}

	set := show()
	assert.Contains(t, set, "Webhook:        set by CARGOSHIP_SLACK_WEBHOOK_URL")
	assert.Contains(t, set, "https://alerts.example.com")

	t.Setenv("CARGOSHIP_SLACK_WEBHOOK_URL", "")
	t.Setenv("CARGOSHIP_WEBHOOK_URL", "")
	unset := show()
	assert.NotContains(t, unset, "(configured)")
	assert.Contains(t, unset, "Webhook:        ⚠️  not set: set CARGOSHIP_SLACK_WEBHOOK_URL")
	assert.Contains(t, unset, "URL:            ⚠️  not set: set CARGOSHIP_WEBHOOK_URL")
}

// numericFlag is the #1651 item 9 record of one numeric flag: a command line
// giving it a bad value, refused with exit 2 and an error holding want, or,
// for a flag another stream owns, what was found and where it is reported.
type numericFlag struct {
	args  []string
	want  string
	owner string
}

// numericFlags is every numeric flag of the command tree (#1651 item 9). A
// new one fails TestNumericFlags_EveryOneIsRecorded until it has a row: a
// bad value it accepts was the issue's "unchecked numbers". SRC is a source
// directory and U an upload URL.
var numericFlags = map[string]numericFlag{
	"alerts configure --smtp-port": {args: []string{"alerts", "configure", "email", "--smtp-host", "h", "--smtp-from", "a@b.c",
		"--recipients", "x@y.z", "--smtp-port", "70000"}, want: "--smtp-port must be 1-65535"},
	"analyze --sample-size":      {args: []string{"analyze", "s3://b/p", "--sampling", "--sample-size", "0"}, want: "--sample-size must be 1 or more"},
	"balance --threshold":        {args: []string{"balance", "U", "--threshold", "0.5"}, want: "--threshold must be 1 or more"},
	"browse --cache-gb":          {args: []string{"browse", "U", "SRC", "--cache-gb", "-1"}, want: "--cache-gb has no effect on cargoship browse"},
	"browse --max-restore-cost":  {args: []string{"browse", "U", "SRC", "--max-restore-cost", "0"}, want: "--max-restore-cost must be more than 0"},
	"browse --restore-days":      {args: []string{"browse", "U", "SRC", "--restore-days", "0"}, want: "--restore-days must be 1 or more"},
	"browse --version":           {args: []string{"browse", "U", "SRC", "--version", "-1"}, want: "--version must be 1 or more"},
	"budget reconcile --min-age": {args: []string{"budget", "reconcile", "--min-age", "-1m"}, want: "--min-age -1m0s is negative"},
	"budget set --cost":          {args: []string{"budget", "set", "p1", "--cost", "-1"}, want: "--cost must be 0 (unlimited) or more"},
	"budget set --cost-alert":    {args: []string{"budget", "set", "p1", "--cost-alert", "2"}, want: "--cost-alert must be between 0.0 and 1.0"},
	"budget set --volume":        {args: []string{"budget", "set", "p1", "--volume", "-1"}, want: "--volume must be 0 (unlimited) or more"},
	"budget set --volume-alert":  {args: []string{"budget", "set", "p1", "--volume-alert", "2"}, want: "--volume-alert must be between 0.0 and 1.0"},
	"cost benchmark-compare --compression-ratio": {args: []string{"cost", "benchmark-compare", "--size-gb", "10", "--files", "10",
		"--compression-ratio", "0"}, want: "--compression-ratio must be above 0"},
	"cost benchmark-compare --dedup-ratio": {args: []string{"cost", "benchmark-compare", "--size-gb", "10", "--files", "10",
		"--dedup-ratio", "-1"}, want: "--dedup-ratio must be above 0"},
	"cost benchmark-compare --files":   {args: []string{"cost", "benchmark-compare", "--size-gb", "10", "--files", "-1"}, want: "--files must be 1 or more"},
	"cost benchmark-compare --size-gb": {args: []string{"cost", "benchmark-compare", "--size-gb", "NaN", "--files", "10"}, want: "--size-gb must be above 0"},
	"cost budget reconcile --min-age":  {args: []string{"cost", "budget", "reconcile", "--min-age", "-1m"}, want: "--min-age -1m0s is negative"},
	"cost budget set --cost":           {args: []string{"cost", "budget", "set", "p1", "--cost", "-1"}, want: "--cost must be 0 (unlimited) or more"},
	"cost budget set --cost-alert":     {args: []string{"cost", "budget", "set", "p1", "--cost-alert", "2"}, want: "--cost-alert must be between 0.0 and 1.0"},
	"cost budget set --volume":         {args: []string{"cost", "budget", "set", "p1", "--volume", "-1"}, want: "--volume must be 0 (unlimited) or more"},
	"cost budget set --volume-alert":   {args: []string{"cost", "budget", "set", "p1", "--volume-alert", "2"}, want: "--volume-alert must be between 0.0 and 1.0"},
	"cost burnrate --days":             {args: []string{"cost", "burnrate", "--days", "0"}, want: "--days must be between 7 and 365"},
	"cost estimate --objects":          {args: []string{"cost", "estimate", "--size", "10GB", "--objects", "-1"}, want: "--objects -1"},
	"cost exhaustion --budget":         {args: []string{"cost", "exhaustion", "--budget", "inf"}, want: "--budget is required and must be"},
	"cost exhaustion --spent":          {args: []string{"cost", "exhaustion", "--budget", "100", "--spent", "-1"}, want: "--spent must be 0 or more"},
	"cost forecast --days":             {args: []string{"cost", "forecast", "--days", "0"}, want: "--days must be between 7 and 90"},
	"cost history --limit":             {args: []string{"cost", "history", "--limit", "-1"}, want: "--limit must be 0 (all) or more"},
	"create keys --bits": {args: []string{"create", "keys", "--name", "n", "--email", "a@b.c", "--no-passphrase",
		"--destination", "SRC", "--type", "rsa", "--bits", "512"}, want: "--bits must be 1024 or more"},
	"create upload --chunk-size-mb":     {owner: "upload stream: checked (create_pipeline.go:162)"},
	"create upload --http2-max-streams": {owner: "upload stream: deprecated, it does nothing, so any value is accepted (#1764)"},
	"create upload --idle-conn-timeout": {args: []string{"create", "upload", "SRC", "--bucket", "b", "--region", "us-east-1", "--idle-conn-timeout", "-1s"},
		want: "--idle-conn-timeout must be 0 (no limit) or more"},
	"create upload --max-idle-conns": {args: []string{"create", "upload", "SRC", "--bucket", "b", "--region", "us-east-1", "--max-idle-conns", "-1"},
		want: "--max-idle-conns must be 0 (no limit on connections per host) or more"},
	"create upload --shards":       {owner: "upload stream: checked (create_pipeline.go:245)"},
	"create upload --workers":      {owner: "upload stream: checked (create_pipeline.go:134)"},
	"dashboard --refresh":          {args: []string{"dashboard", "--refresh", "-1s"}, want: "--refresh must be 0"},
	"dataset prune --keep-last":    {args: []string{"dataset", "prune", "s3://b/p", "--dataset-id", "d", "--keep-last", "0"}, want: "--keep-last must be >= 1"},
	"download --shard-ids":         {args: []string{"download", "s3://b/p", "SRC", "--shard-ids", "0,-1"}, want: "--shard-ids must be 0 or more"},
	"download --workers":           {args: []string{"download", "s3://b/p", "SRC", "--workers", "0"}, want: "--workers must be at least 1"},
	"estimate --bandwidth":         {args: []string{"estimate", "SRC", "--bandwidth", "-1"}, want: "--bandwidth must be 0 (not set) or more"},
	"estimate --max-prefixes":      {args: []string{"estimate", "SRC", "--max-prefixes", "-1"}, want: "--max-prefixes must be 0 (automatic) or more"},
	"fleet monitor --interval":     {args: []string{"fleet", "monitor", "s3://b/p", "--interval", "-1m"}, want: "--interval must be positive"},
	"fleet monitor --min-interval": {args: []string{"fleet", "monitor", "s3://b/p", "--min-interval", "-1m"}, want: "--min-interval must be positive"},
	"fleet monitor --threshold":    {args: []string{"fleet", "monitor", "s3://b/p", "--once", "--threshold", "0s"}, want: "--threshold must be positive"},
	"fleet status --threshold":     {args: []string{"fleet", "status", "s3://b/p", "--threshold", "0s"}, want: "--threshold must be positive"}, // #2207
	"ghostship run --compression-level": {args: []string{"ghostship", "run", "SRC", "s3://b/p", "--writer-id", "w1",
		"--compression-level", "99"}, want: "--compression-level must be 0 (content-aware) or 1-22"},
	"ghostship run --interval": {args: []string{"ghostship", "run", "SRC", "s3://b/p", "--interval", "-1m"}, want: "--interval must be positive"},
	"ghostship run --max-delete-percent": {args: []string{"ghostship", "run", "SRC", "s3://b/p", "--writer-id", "w1",
		"--max-delete-percent", "0"}, want: "--max-delete-percent must be 1-100"},
	"ghostship run --min-interval": {args: []string{"ghostship", "run", "SRC", "s3://b/p", "--min-interval", "-1m"}, want: "--min-interval must be positive"},
	"ghostship run --shard-count":  {args: []string{"ghostship", "run", "SRC", "s3://b/p", "--shard-count", "-1"}, want: "--shard-count must be 1-100"},
	"lifecycle --estimate-size": {args: []string{"lifecycle", "--template", "archive-optimization", "--estimate-size", "-1"},
		want: "--estimate-size must be a size in GB above 0"},
	"lifecycle --estimate-objects": {args: []string{"lifecycle", "--template", "intelligent-tiering", "--estimate-size", "1",
		"--estimate-objects", "-1"}, want: "--estimate-objects -1: give a count of 0 or more"}, // #2444
	"migrate --compression-level": {args: []string{"migrate", "s3://a/b", "s3://b/p", "--compression-level", "99"},
		want: "--compression-level must be 0 (content-aware) or 1-22"},
	"migrate --shard-count":               {args: []string{"migrate", "s3://a/b", "s3://b/p", "--shard-count", "0"}, want: "--shard-count must be 1-100"},
	"profile collect --duration":          {args: []string{"profile", "collect", "--cpu", "--output-dir", "SRC", "--duration", "0"}, want: "--duration must be 1 or more"},
	"restore --cache-gb":                  {args: []string{"restore", "U", "SRC", "--all", "--cache-gb", "-1"}, want: "--cache-gb has no effect on cargoship restore"},
	"restore --max-restore-cost":          {args: []string{"restore", "U", "SRC", "--all", "--max-restore-cost", "0"}, want: "--max-restore-cost must be more than 0"},
	"restore --restore-days":              {args: []string{"restore", "U", "SRC", "--all", "--restore-days", "0"}, want: "--restore-days must be 1 or more"},
	"restore --version":                   {args: []string{"restore", "U", "SRC", "--all", "--version", "-1"}, want: "--version must be 1 or more"},
	"restore jobs download --cache-gb":    {args: []string{"restore", "jobs", "download", "job1", "--cache-gb", "-1"}, want: "--cache-gb has no effect on cargoship restore jobs download"},
	"shell --cache-gb":                    {args: []string{"shell", "U", "--cache-gb", "-1"}, want: "--cache-gb must be 0"},
	"sync --compression-level":            {owner: "upload stream: checked (sync.go:211)"},
	"sync --max-delete-percent":           {owner: "upload stream: checked (sync.go:135)"},
	"sync --shard-count":                  {owner: "upload stream: checked"},
	"upload --compression-level":          {owner: "upload stream: checked (upload.go:202)"},
	"upload --direct-upload-threshold-mb": {owner: "upload stream: checked"},
	"upload --direct-upload-workers": {args: []string{"upload", "SRC", "s3://b/p", "--direct-upload-workers", "-1"},
		want: "--direct-upload-workers must be 0 (the default, 256) or more"},
	"upload --max-delete-percent": {args: []string{"upload", "SRC", "s3://b/p", "--incremental", "--prev-manifest", "m.json",
		"--max-delete-percent", "0"}, want: "--max-delete-percent must be 1-100"}, // #2483 review, I1
	"upload --shard-count": {owner: "upload stream: checked"},
	"upload --tier-archive-days": {args: []string{"upload", "SRC", "s3://b/p", "--auto-tier", "--yes", "--tier-archive-days", "-1"},
		want: "--tier-archive-days must be 0 or more"},
	"upload --tier-cold-days": {args: []string{"upload", "SRC", "s3://b/p", "--auto-tier", "--yes", "--tier-cold-days", "-1"},
		want: "--tier-cold-days must be 0 or more"},
	"upload --tier-hot-days": {args: []string{"upload", "SRC", "s3://b/p", "--auto-tier", "--yes", "--tier-hot-days", "-1"},
		want: "--tier-hot-days must be 0 or more"},
	"upload --tracing-sample-rate": {args: []string{"upload", "SRC", "s3://b/p", "--tracing", "--tracing-sample-rate", "1.5"},
		want: "--tracing-sample-rate must be between 0.0 and 1.0"},
}

// TestNumericFlags_EveryOneIsRecorded walks the command tree for numeric
// flags (#1651 item 9) and requires a numericFlags row for each, and a flag
// for each row. A list of numbers is a numeric flag too (#1760 review round
// 2): download --shard-ids 0,999 dropped 999 without a word.
func TestNumericFlags_EveryOneIsRecorded(t *testing.T) {
	found := map[string]bool{}
	var walk func(c *cobra.Command)
	walk = func(c *cobra.Command) {
		c.LocalFlags().VisitAll(func(f *pflag.Flag) {
			switch strings.TrimSuffix(f.Value.Type(), "Slice") {
			case "int", "int8", "int16", "int32", "int64", "uint", "uint8", "uint16", "uint32", "uint64",
				"float32", "float64", "duration":
				found[strings.TrimPrefix(c.CommandPath()+" --"+f.Name, "cargoship ")] = true
			}
		})
		for _, s := range c.Commands() {
			walk(s)
		}
	}
	walk(NewRootCmd(&bytes.Buffer{}))

	var missing, stale []string
	for k := range found {
		if _, ok := numericFlags[k]; !ok {
			missing = append(missing, k)
		}
	}
	for k, row := range numericFlags {
		if !found[k] {
			stale = append(stale, k)
		}
		if (row.args == nil) == (row.owner == "") {
			t.Errorf("%s: give a refused command line or the owner, not both or neither", k)
		}
	}
	sort.Strings(missing)
	sort.Strings(stale)
	assert.Empty(t, missing, "numeric flags with no numericFlags row: check each one's range, then add it")
	assert.Empty(t, stale, "numericFlags rows for flags that no longer exist")
}

// TestNumericFlags_BadValuesAreUsageErrors runs each numericFlags command
// line (#1651 item 9): a bad value is refused with exit 2, before anything is
// read or written.
func TestNumericFlags_BadValuesAreUsageErrors(t *testing.T) {
	const upload = "s3://b/p/uploads/20261201-a1b2c3d4"
	names := make([]string, 0, len(numericFlags))
	for k, row := range numericFlags {
		if row.args != nil {
			names = append(names, k)
		}
	}
	sort.Strings(names)
	for _, name := range names {
		row := numericFlags[name]
		t.Run(name, func(t *testing.T) {
			configHome(t, "aws:\n  region: us-east-1\n")
			t.Setenv("CARGOSHIP_WRITER_ID", "")
			src := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(src, "f"), []byte("x"), 0o600))
			args := append([]string(nil), row.args...)
			for i, a := range args {
				switch a {
				case "SRC":
					args[i] = src
				case "U":
					args[i] = upload
				}
			}
			// A flag that isn't checked runs the command: bound it.
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			var buf bytes.Buffer
			var err error
			captureStdout(t, func() {
				root := NewRootCmd(&buf)
				root.SetArgs(args)
				root.SetOut(&buf)
				root.SetErr(&buf)
				err = root.ExecuteContext(ctx)
			})
			require.Error(t, err, "%v was accepted:\n%s", args, buf.String())
			assert.Equal(t, ExitUsage, ExitCode(err), "%v: %v", args, err)
			assert.Contains(t, err.Error(), row.want)
		})
	}
}
