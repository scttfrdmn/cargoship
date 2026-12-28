package cmd

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"runtime/pprof"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cargoconfig "github.com/scttfrdmn/cargoship/pkg/aws/config"
)

// TestFalseBooleans_2708AskForNothing pins #2708, 1: an explicit =false of a
// boolean flag that applies only with another asks for nothing, as #2208 and
// #2316 have it (askingFlags), so it isn't refused. Each was refused, exit 2,
// for a flag it turned off. Each case here gets past the flag checks and
// fails at the dead endpoint, or on a config file that isn't there.
func TestFalseBooleans_2708AskForNothing(t *testing.T) {
	src := ignoredFlagsEnv(t)
	upload := "s3://b/p/uploads/u1"
	missing := filepath.Join(t.TempDir(), "none.yaml")
	for _, tt := range []struct {
		name    string
		args    []string
		refusal string
	}{
		{"upload --trust-plaintext-manifest=false", []string{"upload", src, "s3://b/p", "--ignore-budget",
			"--trust-plaintext-manifest=false"}, "--trust-plaintext-manifest applies only with --incremental"},
		{"upload --allow-mixed-roots=false", []string{"upload", src, "s3://b/p", "--ignore-budget",
			"--allow-mixed-roots=false"}, "--allow-mixed-roots applies only with --incremental"},
		{"balance --yes=false", []string{"balance", upload, "--yes=false"}, "--yes applies only with --execute"},
		{"balance --tag-chunks=false", []string{"balance", upload, "--tag-chunks=false"},
			"--tag-chunks applies only with --execute"},
		{"balance --accept-unresolved=false", []string{"balance", upload, "--accept-unresolved=false"},
			"--accept-unresolved goes with --repair, --execute or --dry-run"},
		{"balance --repair --yes=false", []string{"balance", upload, "--repair", "--yes=false"},
			"so --yes doesn't apply to it"},
		{"balance --repair --tag-chunks=false", []string{"balance", upload, "--repair", "--tag-chunks=false"},
			"so --tag-chunks doesn't apply to it"},
		{"ghostship run --config F --allow-empty-source=false", []string{"ghostship", "run", "--config", missing,
			"--allow-empty-source=false"}, "applies only with SOURCE_DIR S3_URL"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			out, err := runRootAll(t, tt.args...)
			if err != nil {
				assert.NotContains(t, err.Error(), tt.refusal, "refused:\n%s", out)
			}
			assert.NotContains(t, out, tt.refusal)
		})
	}
}

// TestProfile_2708StoppedWhenTheCommandFails pins #2708, 2: --profile's CPU
// profile is stopped, and its file written, when the command fails. The root's
// PersistentPostRun stopped it, which cobra runs only after a RunE that
// succeeded, so the file of a failed command was left empty, and the profile
// ran on.
func TestProfile_2708StoppedWhenTheCommandFails(t *testing.T) {
	ignoredFlagsEnv(t)
	dir := t.TempDir()
	for _, v := range []string{"TMPDIR", "TMP", "TEMP"} {
		t.Setenv(v, dir)
	}
	t.Cleanup(func() {
		pprof.StopCPUProfile() // one left running fails every later --profile
		profileAlias = false
	})
	out, err := runRootAll(t, "--profile", "info", "not-a-url")
	require.Error(t, err, out)
	files, gerr := filepath.Glob(filepath.Join(dir, "cpuprofile*"))
	require.NoError(t, gerr)
	require.Len(t, files, 1, "the profile file")
	fi, serr := os.Stat(files[0])
	require.NoError(t, serr)
	assert.NotZero(t, fi.Size(), "the profile was never stopped, so nothing was written")
	assert.NoError(t, pprof.StartCPUProfile(&discard2708{}), "the profile runs on")
}

// discard2708 is an io.Writer that keeps nothing.
type discard2708 struct{}

func (discard2708) Write(p []byte) (int, error) { return len(p), nil }

// TestLocalVerbose_2708TurnsOnDebugLogging pins #2708, 3: download, info,
// list, verify and budget reconcile each have a -v of their own, which
// shadows the root's, so `cargoship -v info …` set only the command's and
// never turned on debug logging. Theirs turns it on too.
func TestLocalVerbose_2708TurnsOnDebugLogging(t *testing.T) {
	ignoredFlagsEnv(t)
	t.Cleanup(func() { Verbose = false })
	for _, args := range [][]string{
		{"-v", "info", "not-a-url"},
		{"info", "--verbose", "not-a-url"},
		{"list", "-v", "not-a-url"},
		{"verify", "-v", "not-a-url"},
		{"download", "-v", "not-a-url"},
		{"budget", "reconcile", "-v"},
	} {
		t.Run(args[0]+" "+args[1], func(t *testing.T) {
			Verbose = false
			out, _ := runRootAll(t, args...)
			assert.True(t, Verbose, "Verbose:\n%s", out)
			assert.True(t, slog.Default().Enabled(context.Background(), slog.LevelDebug), "debug logging")
		})
	}
	t.Run("-v=false", func(t *testing.T) {
		Verbose = false
		_, _ = runRootAll(t, "info", "-v=false", "not-a-url")
		assert.False(t, Verbose)
	})
}

// TestRegion_2708ShapeWarned pins #2708, 4: a --region, or a config file's
// aws.region, that isn't an AWS Region's name is warned of, on one line of
// stderr, before anything is sent, unless an S3 endpoint is set, whose store
// names its regions as it likes. "12" was sent on without a word, to
// s3.12.amazonaws.com. #2708 review: a warning, not a refusal, which hinged
// on finding the endpoint: --region garage was refused with Garage's
// endpoint set in the AWS config file's services section, which it didn't
// look in. It does now. A region from AWS_REGION is the SDK's to judge.
func TestRegion_2708ShapeWarned(t *testing.T) {
	ctx := context.Background()
	clear2708 := func(t *testing.T) {
		t.Helper()
		for _, v := range []string{"AWS_ENDPOINT_URL", "AWS_ENDPOINT_URL_S3", "AWS_REGION", "AWS_DEFAULT_REGION",
			"AWS_PROFILE", "AWS_DEFAULT_PROFILE", "AWS_IGNORE_CONFIGURED_ENDPOINT_URLS"} {
			t.Setenv(v, "")
		}
	}
	// load loads the config with o, and returns its region and what it
	// wrote to stderr.
	load := func(t *testing.T, o cargoconfig.RegionalConfigOptions) (string, string) {
		t.Helper()
		var cfg aws.Config
		var err error
		warned := captureStderr(t, func() { cfg, _, err = loadAWSConfigSource(ctx, o) })
		require.NoError(t, err, "a warning, not a refusal")
		return cfg.Region, warned
	}
	// services writes an AWS config file whose default profile sets an S3
	// endpoint in its services section, as a Garage or MinIO user's does,
	// with more, its other lines.
	services := func(t *testing.T, more string) {
		t.Helper()
		path := filepath.Join(t.TempDir(), "config")
		require.NoError(t, os.WriteFile(path, []byte("[default]\nservices = store\n"+more+"\n[services store]\ns3 =\n"+
			"  endpoint_url = http://127.0.0.1:1\n"), 0o600))
		t.Setenv("AWS_CONFIG_FILE", path)
	}
	for _, tc := range []struct {
		name, yaml, env, region string
		services                string // the AWS config file's default profile's other lines, with services; "-" for none
		warns                   string // "" for none
	}{
		{name: "--region", region: "12", services: "-", warns: `warning: --region "12" isn't the name of an AWS Region`},
		{name: "aws.region", yaml: "aws:\n  region: \"12\"\n", services: "-",
			warns: `.cargoship.yaml sets aws.region "12", which isn't the name of an AWS Region`},
		{name: "a store's, with AWS_ENDPOINT_URL", region: "garage", env: "AWS_ENDPOINT_URL", services: "-"},
		{name: "a store's, with AWS_ENDPOINT_URL_S3", region: "garage", env: "AWS_ENDPOINT_URL_S3", services: "-"},
		{name: "a store's, with its endpoint in the services section", region: "garage"},
		{name: "a store's in the config file, with its endpoint in the services section", yaml: "aws:\n  region: garage\n"},
		{name: "a store's, with configured endpoints ignored", region: "garage",
			services: "ignore_configured_endpoint_urls = true", warns: `warning: --region "garage" isn't`},
		{name: "a Region's name", region: "cn-northwest-1", services: "-"},
		{name: "a Region's name in the config file", yaml: "aws:\n  region: us-gov-west-1\n", services: "-"},
		{name: "AWS_REGION's", env: "AWS_REGION", services: "-"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			configHome(t, tc.yaml)
			clear2708(t)
			if tc.services != "-" {
				services(t, tc.services)
			}
			if tc.env == "AWS_REGION" {
				t.Setenv("AWS_REGION", "12")
			} else if tc.env != "" {
				t.Setenv(tc.env, "http://127.0.0.1:1")
			}
			region, warned := load(t, cargoconfig.RegionalConfigOptions{Region: tc.region})
			if tc.region != "" {
				assert.Equal(t, tc.region, region, "sent on as given")
			}
			if tc.warns == "" {
				assert.Empty(t, warned)
				return
			}
			assert.Contains(t, warned, tc.warns)
			assert.Contains(t, warned, "No S3 endpoint is set, so requests go to AWS in that region")
			assert.Equal(t, 1, strings.Count(warned, "\n"), "one line: %q", warned)
		})
	}
}

// TestConfigValidate_2708WarnsOfARegionThatIsntOne pins #2708, 4, for config
// --validate: an aws.region that isn't an AWS Region's name is a warning, as
// a command that takes its region from the file warns of it, and the
// warning says when AWS_REGION, AWS_DEFAULT_REGION or the profile sets the
// region the commands take. #2708 review: it was an error, exit 2, that said
// a command refuses to run with it, shadowed or not. With an S3 endpoint
// set, there or in the AWS config file's services section, it is a store's,
// and taken. An unquoted number, which every command refuses, is an error.
func TestConfigValidate_2708WarnsOfARegionThatIsntOne(t *testing.T) {
	validate := func(t *testing.T, yaml string) (string, error) {
		t.Helper()
		configHome(t, yaml)
		for _, v := range []string{"AWS_ENDPOINT_URL", "AWS_ENDPOINT_URL_S3", "AWS_REGION", "AWS_DEFAULT_REGION"} {
			t.Setenv(v, "")
		}
		return runRootAll(t, "config", "--validate")
	}
	t.Run("not a Region's name", func(t *testing.T) {
		out, err := validate(t, "aws:\n  region: \"12\"\n")
		require.NoError(t, err, out)
		assert.Contains(t, out, "⚠️  Region: 12 (not an AWS Region's name)")
		assert.Contains(t, out, `aws.region "12" isn't the name of an AWS Region`)
		assert.NotContains(t, out, "refuses to run with it")
	})
	for _, env := range []string{"AWS_REGION", "AWS_DEFAULT_REGION"} {
		t.Run("shadowed by "+env, func(t *testing.T) {
			configHome(t, "aws:\n  region: \"12\"\n")
			for _, v := range []string{"AWS_ENDPOINT_URL", "AWS_ENDPOINT_URL_S3", "AWS_REGION", "AWS_DEFAULT_REGION"} {
				t.Setenv(v, "")
			}
			t.Setenv(env, "us-west-2")
			out, err := runRootAll(t, "config", "--validate")
			require.NoError(t, err, out)
			assert.Contains(t, out, `⚠️  Region: 12 (not an AWS Region's name; unused, as `+env+` sets "us-west-2")`)
			assert.Contains(t, out, `commands don't use it now, as `+env+` sets "us-west-2"`)
		})
	}
	t.Run("shadowed by the profile", func(t *testing.T) {
		configHome(t, "aws:\n  region: \"12\"\n")
		for _, v := range []string{"AWS_ENDPOINT_URL", "AWS_ENDPOINT_URL_S3", "AWS_REGION", "AWS_DEFAULT_REGION"} {
			t.Setenv(v, "")
		}
		path := filepath.Join(t.TempDir(), "config")
		require.NoError(t, os.WriteFile(path, []byte("[default]\nregion = eu-west-1\n"), 0o600))
		t.Setenv("AWS_CONFIG_FILE", path)
		out, err := runRootAll(t, "config", "--validate")
		require.NoError(t, err, out)
		assert.Contains(t, out, `unused, as the AWS profile sets "eu-west-1"`)
	})
	t.Run("a store's", func(t *testing.T) {
		configHome(t, "aws:\n  region: garage\n")
		for _, v := range []string{"AWS_ENDPOINT_URL", "AWS_ENDPOINT_URL_S3", "AWS_REGION", "AWS_DEFAULT_REGION"} {
			t.Setenv(v, "")
		}
		path := filepath.Join(t.TempDir(), "config")
		require.NoError(t, os.WriteFile(path, []byte("[default]\nservices = store\n\n[services store]\ns3 =\n"+
			"  endpoint_url = http://127.0.0.1:1\n"), 0o600))
		t.Setenv("AWS_CONFIG_FILE", path)
		out, err := runRootAll(t, "config", "--validate")
		require.NoError(t, err, out)
		assert.Contains(t, out, "✅ Region: garage")

		t.Setenv("AWS_CONFIG_FILE", filepath.Join(t.TempDir(), "none"))
		t.Setenv("AWS_ENDPOINT_URL_S3", "http://127.0.0.1:1")
		out, err = runRootAll(t, "config", "--validate")
		require.NoError(t, err, out)
		assert.Contains(t, out, "✅ Region: garage")
	})
	t.Run("an unquoted number", func(t *testing.T) {
		out, err := validate(t, "aws:\n  region: 12\n")
		require.Error(t, err, out)
		assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
		assert.Contains(t, out, "aws.region takes a region's name, such as us-east-1, not the number 12")
	})
}
