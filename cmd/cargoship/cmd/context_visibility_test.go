package cmd

import (
	"bufio"
	"bytes"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	homedir "github.com/mitchellh/go-homedir"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	contextpkg "github.com/scttfrdmn/cargoship/pkg/context"
)

// topLevelDocPage matches a generated page for a top-level command
// (docs/gen/cli/cargoship_<name>.md); subcommand pages carry a second "_".
var topLevelDocPage = regexp.MustCompile(`^cargoship_([^_]+)\.md$`)

// documentedTopLevelCommands lists every top-level command with a page under
// docs/gen/cli. That tree is generated from the full cobra tree, so it is the
// set a user should be able to find from `cargoship help`.
func documentedTopLevelCommands(t *testing.T) []string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join("..", "..", "..", "docs", "gen", "cli"))
	require.NoError(t, err)
	var names []string
	for _, e := range entries {
		if m := topLevelDocPage.FindStringSubmatch(e.Name()); m != nil {
			names = append(names, m[1])
		}
	}
	sort.Strings(names)
	require.Greater(t, len(names), 20, "docs/gen/cli looks empty")
	return names
}

// helpListing returns the command names in the "Available Commands:" block.
func helpListing(out string) map[string]bool {
	got := map[string]bool{}
	in := false
	sc := bufio.NewScanner(strings.NewReader(out))
	for sc.Scan() {
		line := sc.Text()
		switch {
		case strings.HasPrefix(line, "Available Commands:"):
			in = true
		case in && strings.TrimSpace(line) == "":
			in = false
		case in:
			if f := strings.Fields(line); len(f) > 0 {
				got[f[0]] = true
			}
		}
	}
	return got
}

// completionListing returns the candidates `__complete` printed, stopping at
// the ":<directive>" line.
func completionListing(out string) map[string]bool {
	got := map[string]bool{}
	sc := bufio.NewScanner(strings.NewReader(out))
	for sc.Scan() {
		line := sc.Text()
		if strings.HasPrefix(line, ":") {
			break
		}
		if name, _, _ := strings.Cut(line, "\t"); name != "" {
			got[name] = true
		}
	}
	return got
}

// TestHelpAndCompletion_ListEveryCommandInEveryContext pins #1298: the
// pkg/context filter kept a stale allow-list from before upload, sync,
// restore, info and most other commands existed, and hid everything else.
// `cargoship help` and shell completion showed 9 of the 33 documented
// commands, while un-hiding the deliberately hidden man and mddocs. A context
// may never hide a command.
func TestHelpAndCompletion_ListEveryCommandInEveryContext(t *testing.T) {
	want := append(documentedTopLevelCommands(t), "completion", "help")
	// go-homedir caches the first home it sees, which may be an earlier
	// test's deleted temp dir; drop the cache so the context file lands here.
	freshHome(t)
	homedir.Reset()
	t.Cleanup(homedir.Reset)
	mgr := contextpkg.NewManager(slog.New(slog.DiscardHandler))

	for _, ctx := range contextpkg.GetAvailableContexts() {
		require.NoError(t, mgr.SwitchTo(ctx))
		for _, tc := range []struct {
			args  []string
			parse func(string) map[string]bool
		}{
			{[]string{"help"}, helpListing},
			{[]string{"--help"}, helpListing},
			{[]string{"--context", string(ctx), "help"}, helpListing},
			{[]string{"__complete", ""}, completionListing},
		} {
			t.Run(string(ctx)+"/"+strings.Join(tc.args, " "), func(t *testing.T) {
				var out bytes.Buffer
				root := NewRootCmd(&out)
				root.SetArgs(tc.args)
				root.SetOut(&out)
				root.SetErr(&bytes.Buffer{})
				require.NoError(t, root.Execute())

				got := tc.parse(out.String())
				var missing []string
				for _, name := range want {
					if !got[name] {
						missing = append(missing, name)
					}
				}
				assert.Empty(t, missing, "commands missing from %q in the %s context; output:\n%s",
					strings.Join(tc.args, " "), ctx, out.String())
				for _, hidden := range []string{"man", "mddocs"} {
					assert.False(t, got[hidden], "%s is Hidden on purpose and must stay hidden", hidden)
				}
			})
		}
	}
}
