package cmd

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"runtime/pprof"
	"testing"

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
		profile = false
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

// TestRegion_2708ShapeChecked pins #2708, 4: a --region, or a config file's
// aws.region, that isn't an AWS Region's name is refused before anything is
// sent, exit 2, unless an S3 endpoint is set, whose store names its regions
// as it likes. "12" was sent on, to s3.12.amazonaws.com.
func TestRegion_2708ShapeChecked(t *testing.T) {
	ctx := context.Background()
	clear2708 := func(t *testing.T) {
		t.Helper()
		for _, v := range []string{"AWS_ENDPOINT_URL", "AWS_ENDPOINT_URL_S3", "AWS_REGION", "AWS_DEFAULT_REGION",
			"AWS_PROFILE", "AWS_DEFAULT_PROFILE"} {
			t.Setenv(v, "")
		}
	}
	t.Run("--region", func(t *testing.T) {
		configHome(t, "")
		clear2708(t)
		_, _, err := loadAWSConfigSource(ctx, cargoconfig.RegionalConfigOptions{Region: "12"})
		require.Error(t, err)
		assert.True(t, errors.Is(err, ErrUsage), "exit 2: %v", err)
		assert.Contains(t, err.Error(), `--region "12" isn't the name of an AWS Region`)
	})
	t.Run("aws.region", func(t *testing.T) {
		configHome(t, "aws:\n  region: \"12\"\n")
		clear2708(t)
		_, _, err := loadAWSConfigSource(ctx, cargoconfig.RegionalConfigOptions{})
		require.Error(t, err)
		assert.True(t, errors.Is(err, ErrUsage), "exit 2: %v", err)
		assert.Contains(t, err.Error(), `.cargoship.yaml sets aws.region "12", which isn't the name of an AWS Region`)
	})
	for _, env := range []string{"AWS_ENDPOINT_URL", "AWS_ENDPOINT_URL_S3"} {
		t.Run("an S3-compatible store's, with "+env, func(t *testing.T) {
			configHome(t, "")
			clear2708(t)
			t.Setenv(env, "http://127.0.0.1:1")
			cfg, source, err := loadAWSConfigSource(ctx, cargoconfig.RegionalConfigOptions{Region: "garage"})
			require.NoError(t, err)
			assert.Equal(t, "garage", cfg.Region)
			assert.Equal(t, cargoconfig.RegionFromFlag, source)
		})
	}
	t.Run("a Region's name", func(t *testing.T) {
		configHome(t, "aws:\n  region: us-gov-west-1\n")
		clear2708(t)
		for _, o := range []cargoconfig.RegionalConfigOptions{{Region: "cn-northwest-1"}, {}} {
			_, _, err := loadAWSConfigSource(ctx, o)
			require.NoError(t, err, "%+v", o)
		}
	})
}

// TestConfigValidate_2708RefusesARegionThatIsntOne pins #2708, 4, for config
// --validate: an aws.region that isn't an AWS Region's name is an error, exit
// 2, as a command that takes its region from the file refuses it; with an S3
// endpoint set it is a store's, and taken.
func TestConfigValidate_2708RefusesARegionThatIsntOne(t *testing.T) {
	configHome(t, "aws:\n  region: \"12\"\n")
	t.Setenv("AWS_ENDPOINT_URL", "")
	t.Setenv("AWS_ENDPOINT_URL_S3", "")
	out, err := runRootAll(t, "config", "--validate")
	require.Error(t, err, out)
	assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
	assert.Contains(t, out, "❌ Region: 12 (not an AWS Region's name)")
	assert.Contains(t, out, `aws.region "12" isn't the name of an AWS Region`)

	t.Setenv("AWS_ENDPOINT_URL_S3", "http://127.0.0.1:1")
	out, err = runRootAll(t, "config", "--validate")
	require.NoError(t, err, out)
	assert.Contains(t, out, "✅ Region: 12")
}
