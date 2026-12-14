package cmd

import (
	"bytes"
	"regexp"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/scttfrdmn/cargoship/pkg/aws/costs"
	s3pkg "github.com/scttfrdmn/cargoship/pkg/aws/s3"
	"github.com/scttfrdmn/cargoship/pkg/pipeline"
)

// findCmd returns the subcommand of root at path ("ghostship iam-policy").
func findCmd(t *testing.T, root *cobra.Command, path string) *cobra.Command {
	t.Helper()
	c, _, err := root.Find(strings.Fields(path))
	require.NoError(t, err, path)
	require.Equal(t, strings.Fields(path)[len(strings.Fields(path))-1], c.Name(), path)
	return c
}

// helpOf is everything a command's help prints: its text and every flag's.
func helpOf(c *cobra.Command) string {
	var b strings.Builder
	b.WriteString(c.Short + "\n" + c.Long + "\n" + c.Example + "\n")
	b.WriteString(c.Flags().FlagUsages())
	return b.String()
}

// TestHelp_1254 pins the help-text defects of #1254 that still held on main.
func TestHelp_1254(t *testing.T) {
	root := NewRootCmd(&bytes.Buffer{})
	tests := []struct {
		cmd      string
		absent   []string
		required []string
	}{
		// A writer can overwrite its own objects: PutObject has no
		// if-none-match condition. Only Versioning/Object Lock keeps old bytes.
		{cmd: "ghostship iam-policy", absent: []string{"never delete or overwrite"}, required: []string{"overwrite", "Versioning"}},
		// The flag's default was 3 while unset meant content-aware.
		{cmd: "upload", absent: []string{"(default 3)", "--compression-level 19", "6-9, 10+", "e.g., :9090", "adaptive staging", "CargoHold"},
			required: []string{"localhost:9090", "9-22"}},
		{cmd: "sync", absent: []string{"(default 3)"}},
		{cmd: "migrate", absent: []string{"(default 3)", "CargoHold"}},
		{cmd: "scuttle", absent: []string{"ALL CargoShip data", "Rate-limited"}, required: []string{"every object under"}},
		{cmd: "fleet status", absent: []string{"the same destination the agents back up to"}, required: []string{"--config-url"}},
		{cmd: "fleet monitor", absent: []string{"the same destination the agents back up to"}},
		{cmd: "fleet lock-status", absent: []string{"the same destination the agents back up to"}},
		{cmd: "config", absent: []string{"Environment variables (CARGOSHIP_*)"}},
		{cmd: "restore", absent: []string{"combine --file with others"}, required: []string{"Deep Archive", "48 h"}},
		{cmd: "analyze", absent: []string{"re-gration", "re-grat"}}, // #1300: "re-grating" too
		{cmd: "list", absent: []string{"~30KB"}},
		{cmd: "info", absent: []string{"~30KB"}},
		{cmd: "download", absent: []string{"~30KB"}},
	}
	for _, tc := range tests {
		t.Run(tc.cmd, func(t *testing.T) {
			help := helpOf(findCmd(t, root, tc.cmd))
			for _, s := range tc.absent {
				assert.NotContains(t, help, s)
			}
			for _, s := range tc.required {
				assert.Contains(t, help, s)
			}
		})
	}
}

// uploadIDInHelp finds what help text gives as an upload ID: a date and what
// follows it. #2191 (docs review 5, P2-12): it matched only after uploads/,
// --upload-id and a few subcommands, so `resume clean ID` and an "e.g., ID"
// in prose went unchecked.
var uploadIDInHelp = regexp.MustCompile(`\b(\d{8}-[0-9A-Za-z-]+)`)

// TestHelp_ExampleUploadIDsHaveTheRealForm pins #1254: examples used IDs such
// as 20231208-123456-abcd1234 and 20240101-abc123, which upload never makes.
// The form upload makes is YYYYMMDD-<16 hex> (manifest.NewUploadID). #2191
// (docs review 5, P2-12): examples kept the 8 hex digits of an upload made
// before v0.51.0 (#1436), which no upload made now has, so help shows the
// current form only.
func TestHelp_ExampleUploadIDsHaveTheRealForm(t *testing.T) {
	real := regexp.MustCompile(`^\d{8}-[0-9a-f]{16}$`)
	var walk func(c *cobra.Command)
	walk = func(c *cobra.Command) {
		for _, m := range uploadIDInHelp.FindAllStringSubmatch(helpOf(c), -1) {
			assert.Regexp(t, real, m[1], "%q help example upload ID", c.CommandPath())
		}
		for _, sub := range c.Commands() {
			walk(sub)
		}
	}
	walk(NewRootCmd(&bytes.Buffer{}))
}

// TestCompressionLevel_DefaultIsContentAware pins #1254: --compression-level
// defaults to 0, content-aware, on every command that takes it.
func TestCompressionLevel_DefaultIsContentAware(t *testing.T) {
	root := NewRootCmd(&bytes.Buffer{})
	for _, path := range []string{"upload", "sync", "migrate", "ghostship run"} {
		f := findCmd(t, root, path).Flags().Lookup("compression-level")
		require.NotNil(t, f, path)
		assert.Equal(t, "0", f.DefValue, "%s --compression-level default", path)
	}
}

// TestAnalyzeTable_NoRegration pins #1254: the savings block was headed
// "After CargoShip Re-gration".
func TestAnalyzeTable_NoRegration(t *testing.T) {
	result := &costs.S3AnalysisResult{
		BucketName:     "b",
		BucketStats:    &s3pkg.BucketStats{},
		CurrentCosts:   &costs.CurrentCostBreakdown{},
		ProjectedCosts: &costs.ProjectedCostBreakdown{},
		Savings:        &costs.SavingsAnalysis{},
		MigrationCost:  &costs.MigrationCostEstimate{},
	}
	var buf bytes.Buffer
	require.NoError(t, outputAnalysisTable(&buf, result, true, false))
	out := buf.String()
	assert.NotContains(t, strings.ToLower(out), "re-gration")
	assert.Contains(t, out, "After migrating to CargoShip")
}

// TestIAMPolicyFooter_NoAppendOnlyClaim pins #1254: the footer said "a
// compromised writer can only append to its own prefix", but PutObject lets it
// overwrite its own objects.
func TestIAMPolicyFooter_NoAppendOnlyClaim(t *testing.T) {
	var out, errb bytes.Buffer
	root := NewRootCmd(&out)
	root.SetErr(&errb)
	root.SetArgs([]string{"ghostship", "iam-policy", "s3://b/base", "--writer-id", "w1"})
	require.NoError(t, root.Execute())
	assert.NotContains(t, errb.String(), "can only append")
	assert.Contains(t, errb.String(), "Versioning")
	assert.Contains(t, out.String(), `"Statement"`, "the policy JSON left stdout")
	assert.NotContains(t, out.String(), "Versioning", "the footer belongs on stderr, apart from the policy")
}

// TestCompressionBands_MatchTheHelp pins the bands upload's help states
// (#1254): it said "6-9, 10+", but 9 maps to zstd's best tier.
func TestCompressionBands_MatchTheHelp(t *testing.T) {
	want := func(level int) string {
		switch {
		case level <= 2:
			return "fastest"
		case level <= 5:
			return "default"
		case level <= 8:
			return "better"
		}
		return "best"
	}
	for level := 1; level <= 22; level++ {
		assert.Equal(t, want(level), pipeline.EffectiveZstdTier(level), "level %d", level)
	}
}
