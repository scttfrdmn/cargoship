package cmd

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestUpload_DirectWorkersBesideThresholdZero_3027 pins #3027, 1: upload
// took --direct-upload-workers beside --direct-upload-threshold-mb 0, ran
// chunked, exit 0, and used the workers nowhere: threshold 0 turns the
// automatic choice of direct mode off, and directTuningRefusal counted it as
// asking for nothing. It is refused now, as --direct-upload=false beside the
// workers is (#2895), unless direct mode is chosen outright, or a resume
// keeps its upload's mode, which may be direct (#2937 warns of workers a
// chunked resume drops). An --incremental isn't kept direct past threshold
// 0 (upload.go's mode switch), so it is refused there too.
func TestUpload_DirectWorkersBesideThresholdZero_3027(t *testing.T) {
	src := ignoredFlagsEnv(t)
	const refused = "--direct-upload-workers 8 tunes direct mode, and --direct-upload-threshold-mb 0 turns its " +
		"automatic choice off, so direct mode isn't used; leave it off, or give --direct-upload"
	base := []string{"upload", src, "s3://b/p", "--direct-upload-threshold-mb", "0"}
	for _, extra := range [][]string{
		{"--direct-upload-workers", "8"},
		{"--direct-upload-workers", "8", "--direct-upload=false", "--force-direct-upload=false"},
		{"--direct-upload-workers", "8", "--incremental", "--prev-manifest", filepath.Join(src, "m.json")}, // read later
	} {
		out, err := runRoot(t, append(append([]string{}, base...), extra...)...)
		require.Error(t, err, "%v:\n%s", extra, out)
		assert.Equal(t, ExitUsage, ExitCode(err), "%v: %v", extra, err)
		if slices.Contains(extra, "--direct-upload=false") {
			assert.Contains(t, err.Error(), "--direct-upload=false packs every file into chunks", "#2895's refusal first")
			continue
		}
		assert.Contains(t, err.Error(), refused, "%v", extra)
	}

	for _, extra := range [][]string{
		{"--direct-upload-workers", "8", "--direct-upload"},
		{"--direct-upload-workers", "8", "--force-direct-upload"},
		{"--direct-upload-workers", "8", "--resume"},
		{"--direct-upload-workers", "0"}, // the default
	} {
		_, err := runRoot(t, append(append([]string{}, base...), extra...)...)
		require.Error(t, err, "%v: each runs on to the dead endpoint, if not before", extra)
		assert.NotContains(t, err.Error(), "tunes direct mode", "%v", extra)
	}
}

// TestCost_BareRefusesItsFlags_3027 pins #3027, 2: the bare `cost` prints
// its help, and took --json, and --region, and printed the help, exit 0,
// where a script asked for a document (#2958 fixed `cost budget`). Each is
// refused now, exit 2. Set to what asks for nothing, they print the help.
// The Long help's example of a budget status was `cargoship cost budget`,
// which prints the group's help.
func TestCost_BareRefusesItsFlags_3027(t *testing.T) {
	ignoredFlagsEnv(t)
	for _, args := range [][]string{
		{"cost", "--json"},
		{"cost", "--region", "us-west-2"},
		{"cost", "-r", "us-west-2", "--json"},
	} {
		out, err := runRootAll(t, args...)
		require.Error(t, err, "%v:\n%s", args, out)
		assert.Equal(t, ExitUsage, ExitCode(err), "%v: %v", args, err)
		assert.Contains(t, err.Error(), "cargoship cost only prints its help", "%v", args)
		assert.NotContains(t, out, "Usage:", "%v printed its help", args)
	}
	for _, args := range [][]string{{"cost"}, {"cost", "--json=false"}, {"cost", "--region", ""}} {
		out, err := runRootAll(t, args...)
		require.NoError(t, err, "%v", args)
		assert.Contains(t, out, "Usage:", "%v prints its help", args)
	}

	out, err := runRootAll(t, "cost", "--help")
	require.NoError(t, err)
	assert.Contains(t, out, "cargoship cost budget status\n")
	assert.NotContains(t, out, "cargoship cost budget\n", "the example prints the group's help")
}

// TestConfigShow_ShowsTheBatchSizeUsed_3027 pins #3027, 3: config --show
// gave magika.batch_size as the file set it, 0, where the detector uses the
// default, 100, below 1 (#2896: --show gives the value the commands take).
func TestConfigShow_ShowsTheBatchSizeUsed_3027(t *testing.T) {
	for _, tc := range []struct{ set, want string }{
		{"0", "batch_size: 100"}, // a negative is refused (TestNegativeBatchSize_StopsEveryCommand_3027)
		{"7", "batch_size: 7"},
	} {
		configHome(t, "magika:\n  batch_size: "+tc.set+"\n")
		out, err := runRootAll(t, "config", "--show")
		require.NoError(t, err, out)
		assert.Contains(t, out, tc.want, "batch_size: %s", tc.set)
	}
}

// TestConfig_AFileFlagIsConfigsAlone_3027 pins #3027, 5: config --show and
// --validate refused a --file that couldn't be read, or set what no command
// takes, saying "every command but config --edit refuses to run with it",
// though no other command reads --file. They name the file now, and say
// that config alone refuses it. Where --file names the file the commands
// read, every command does refuse it, and they say so, as before.
func TestConfig_AFileFlagIsConfigsAlone_3027(t *testing.T) {
	const bad = "magika:\n  timeout: 0s\n"
	home := unparseableConfigHome(t, "aws:\n  region: us-east-1\n")
	other := filepath.Join(t.TempDir(), "other.yaml")
	require.NoError(t, os.WriteFile(other, []byte(floored(bad)), 0o600))
	missing := filepath.Join(t.TempDir(), "nonexist.yaml")
	for _, file := range []string{other, missing} {
		for _, mode := range []string{"--show", "--validate"} {
			out, err := runRootAll(t, "config", mode, "--file", file)
			require.Error(t, err, "%s --file %s:\n%s", mode, file, out)
			assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
			assert.NotContains(t, err.Error(), "every command but config --edit", "%s --file %s", mode, file)
			assert.Contains(t, err.Error(), "only config refuses --file "+file+": no other command reads --file",
				"%s --file %s", mode, file)
		}
	}

	require.NoError(t, os.WriteFile(home, []byte(bad), 0o600))
	for _, mode := range []string{"--show", "--validate"} {
		for _, args := range [][]string{{"config", mode}, {"config", mode, "--file", home}} {
			out, err := runRootAll(t, args...)
			require.Error(t, err, "%v:\n%s", args, out)
			assert.Contains(t, err.Error(), "every command but config --edit refuses to run with it", "%v", args)
		}
	}
}

// TestNegativeBatchSize_StopsEveryCommand_3027 pins #3027, 3, as decided in
// review: a negative magika.batch_size was taken for the default, 100, with
// no word, by every command and by config --validate. It stops each of them
// now, exit 2, naming the key; 0 still means the default.
func TestNegativeBatchSize_StopsEveryCommand_3027(t *testing.T) {
	for _, args := range [][]string{
		{"config", "--validate"},
		{"config", "--show"},
		{"upload", "SRC", "s3://b/p", "--ignore-budget"},
		{"list", "s3://b/p"},
	} {
		t.Run(args[0]+" "+args[1], func(t *testing.T) {
			src := ignoredFlagsEnv(t)
			configHome(t, "aws:\n  region: us-east-1\nmagika:\n  batch_size: -1\n")
			args := slices.Clone(args)
			for i := range args {
				if args[i] == "SRC" {
					args[i] = src
				}
			}
			out, err := runRootAll(t, args...)
			require.Error(t, err, "%v ran with batch_size: -1:\n%s", args, out)
			assert.Equal(t, ExitUsage, ExitCode(err), "%v: %v", args, err)
			assert.Contains(t, err.Error(), "magika.batch_size must be 0, for the default of 100, or more, not -1", "%v", args)
		})
	}
}
