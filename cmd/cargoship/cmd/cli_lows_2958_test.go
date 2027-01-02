package cmd

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestCostExhaustion_2958AnExplicitSpentOfZero pins #2958, 1: runExhaustion
// took a --spent of 0 for none, and put the cost records' total in its place,
// so a spend of 0 couldn't be asked about: with $5.00 recorded for the
// project, --spent 0 reported a Current Spend of $5.00. Only a --spent not
// given is the records' total now.
func TestCostExhaustion_2958AnExplicitSpentOfZero(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{name: "no --spent: the cost records' total", want: "Current Spend:   $5.00"},
		{name: "--spent 0", args: []string{"--spent", "0"}, want: "Current Spend:   $0.00"},
		{name: "--spent 2", args: []string{"--spent", "2"}, want: "Current Spend:   $2.00"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			def := budgetStoreHome(t, "")
			writeNoSettingsConfig(t)
			writeSpendDays(t, def, "p2958", 10)

			out, err := runCost(t, append([]string{"exhaustion", "p2958", "--budget", "100", "--region", "us-east-1"},
				tc.args...)...)
			require.NoError(t, err, out)
			assert.Contains(t, out, tc.want)
		})
	}
}

// TestCostBudgetGroups_2958RefuseAnInheritedJSON pins #2958, 2: cost budget
// and cost budget entry inherit cost's --json, and printed their help, exit
// 0, with it, where a script asked for a document. Their commands refuse an
// inherited --json, exit 2 (refuseInheritedJSON, #1649), and the groups do
// now; without it they print their help, as before.
func TestCostBudgetGroups_2958RefuseAnInheritedJSON(t *testing.T) {
	ignoredFlagsEnv(t)
	for _, args := range [][]string{{"cost", "budget"}, {"cost", "budget", "entry"}} {
		out, err := runRootAll(t, append(args, "--json")...)
		require.Error(t, err, "%v --json:\n%s", args, out)
		assert.Equal(t, ExitUsage, ExitCode(err), "%v --json: %v", args, err)
		assert.Contains(t, err.Error(), "prints no JSON")
		assert.NotContains(t, out, "Usage:", "%v --json printed its help", args)

		out, err = runRootAll(t, args...)
		require.NoError(t, err, "%v", args)
		assert.Contains(t, out, "Usage:", "%v prints its help", args)
	}
}

// TestCreateUpload_2958CleanupFlagsAreExclusive pins #2958, 3: create upload
// took --cleanup-on-failure with --no-cleanup, and --no-cleanup won, without
// a word. Together they are a usage error now, exit 2, as balance's
// --execute and --dry-run are.
func TestCreateUpload_2958CleanupFlagsAreExclusive(t *testing.T) {
	src := ignoredFlagsEnv(t)
	out, err := runRootAll(t, "create", "upload", src, "--bucket", "b", "--cleanup-on-failure", "--no-cleanup")
	require.Error(t, err, out)
	assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
	assert.Contains(t, err.Error(), "--cleanup-on-failure and --no-cleanup can't be used together") // #3026: markExclusive's
}

// TestShardStrategy_2958InAnyCase pins #2958, 4: --shard-strategy was
// compared exactly, so HASH was a usage error, where --storage-class
// glacier_ir is taken. upload, sync and ghostship run lower-case it now. A
// --compression-level of 99, checked next, stops each before it reaches S3.
func TestShardStrategy_2958InAnyCase(t *testing.T) {
	src := ignoredFlagsEnv(t)
	for _, command := range [][]string{
		{"upload", src, "s3://b/p"},
		{"sync", src, "s3://b/p"},
		{"ghostship", "run", src, "s3://b/p", "--writer-id", "w1"},
	} {
		for _, strategy := range []string{"HASH", "Round-Robin", "Directory"} {
			args := append(append([]string{}, command...), "--shard-strategy", strategy, "--compression-level", "99")
			_, err := runRootAll(t, args...)
			require.Error(t, err, "%v", args)
			assert.NotContains(t, err.Error(), "shard strategy", "%v", args)
			assert.Contains(t, err.Error(), "compression", "%v: it got past --shard-strategy", args)
		}
	}

	for _, tc := range []struct{ in, want string }{
		{"HASH", "hash"}, {"Round-Robin", "round-robin"}, {"size", "size"}, {"TYPE", "type"}, {"", ""},
	} {
		got := tc.in
		require.NoError(t, validateShardStrategy(&got), tc.in)
		assert.Equal(t, tc.want, got, "%q is read as %q", tc.in, tc.want)
	}
	bogus := "Bogus"
	err := validateShardStrategy(&bogus)
	require.ErrorIs(t, err, ErrUsage)
	assert.Contains(t, err.Error(), `"bogus"`)
}

// TestConfigValidate_2958ShardStrategyInAnyCase pins #2958, 4, for
// cargohold.shard_strategy: config --validate called HASH invalid. No
// command reads the key, so since #3171 config --validate refuses it, exit
// 2, as a key nothing reads, in any case, and judges no value of it.
func TestConfigValidate_2958ShardStrategyInAnyCase(t *testing.T) {
	isolatedHome(t)
	for _, value := range []string{"HASH", "hash"} {
		path := filepath.Join(t.TempDir(), "cfg.yaml")
		require.NoError(t, os.WriteFile(path, []byte(floored("cargohold:\n  shard_strategy: "+value+"\n")), 0o600))
		out, err := runRootAll(t, "config", "--validate", "--file", path)
		require.Error(t, err, out)
		assert.Equal(t, ExitUsage, ExitCode(err), "%v", err)
		assert.Contains(t, err.Error(), "cargohold.shard_strategy (line 2) is not a key CargoShip reads")
		assert.NotContains(t, err.Error()+out, "Invalid shard strategy")
	}
}
