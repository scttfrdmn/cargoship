package cmd

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestGroupCommands_RejectAMistypedSubcommand pins #1461: a group command
// (one with subcommands) ran no check on its arguments, so a mistyped
// subcommand printed the group's help and exited 0. `ghostship scutle box1`
// revoked nothing and reported success; `context swtich repl` left the context
// unchanged. Each is now a usage error that names the command and suggests
// the one meant. A group on its own still prints its help and exits 0.
func TestGroupCommands_RejectAMistypedSubcommand(t *testing.T) {
	tests := []struct {
		args []string
		typo string
		want string // the suggestion
	}{
		{[]string{"ghostship", "scutle", "box1"}, "scutle", "scuttle"},
		{[]string{"fleet", "monitr", "s3://b/p"}, "monitr", "monitor"},
		{[]string{"cost", "projcts", "--json"}, "projcts", "projects"},
		{[]string{"budget", "sett", "p1"}, "sett", "set"},
		{[]string{"dataset", "lst", "s3://b/p"}, "lst", "list"},
		{[]string{"restore", "jobs", "lst"}, "lst", "list"},
		{[]string{"profile", "colect"}, "colect", "collect"},
		{[]string{"dvc", "stage", "s3://b/p"}, "stage", "stages"},
		{[]string{"alerts", "tst"}, "tst", "test"},
		{[]string{"context", "swtich", "repl"}, "swtich", "switch"},
	}
	for _, tt := range tests {
		t.Run(strings.Join(tt.args, " "), func(t *testing.T) {
			out, err := runRoot(t, tt.args...)
			require.Error(t, err, "output: %s", out)
			require.Equal(t, ExitUsage, ExitCode(err), "%v", err)
			require.Contains(t, err.Error(), `unknown command "`+tt.typo+`"`)
			require.Contains(t, err.Error(), "Did you mean this?\n")
			require.Contains(t, err.Error(), "\t"+tt.want+"\n")
		})
	}
}

// TestConfig_RejectsAnArgument: config takes flags only, and `config show`
// printed the help and exited 0 (#1461). It's a usage error that points at the
// flag.
func TestConfig_RejectsAnArgument(t *testing.T) {
	tests := []struct {
		arg  string
		want string
	}{
		{"show", `unknown command "show" for "cargoship config"; did you mean --show?`},
		{"bogus", `unknown command "bogus" for "cargoship config"`},
	}
	for _, tt := range tests {
		t.Run(tt.arg, func(t *testing.T) {
			out, err := runRoot(t, "config", tt.arg)
			require.Error(t, err, "output: %s", out)
			require.Equal(t, ExitUsage, ExitCode(err), "%v", err)
			require.Contains(t, err.Error(), tt.want)
		})
	}
}

// TestGroupCommands_OnTheirOwnShowHelp: the fix for #1461 leaves a group run
// with no subcommand as it was: its help, and exit 0.
func TestGroupCommands_OnTheirOwnShowHelp(t *testing.T) {
	for _, group := range []string{"ghostship", "fleet", "cost", "budget", "dataset", "profile", "dvc", "alerts"} {
		t.Run(group, func(t *testing.T) {
			out, err := runRoot(t, group)
			require.NoError(t, err)
			require.Contains(t, out, "Available Commands:")
		})
	}
	out, err := runRoot(t, "restore", "jobs")
	require.NoError(t, err)
	require.Contains(t, out, "Available Commands:")
}

// TestDownloadHelp_SelectorTable: download's help lists the three selectors in
// one aligned table, and no longer says shard IDs run 0-7. An upload's shard
// count varies (#1464).
func TestDownloadHelp_SelectorTable(t *testing.T) {
	long := NewDownloadCmd().Long
	require.NotContains(t, long, "0-7")
	col := -1
	for _, line := range strings.Split(long, "\n") {
		for _, sel := range []string{"--pattern", "--files", "--shard-ids"} {
			if !strings.HasPrefix(line, "  "+sel+" ") {
				continue
			}
			i := strings.Index(line, ":")
			if col == -1 {
				col = i
			}
			require.Equal(t, col, i, "the selector table is misaligned at %q", line)
		}
	}
	require.NotEqual(t, -1, col, "the selector table is missing")
}
